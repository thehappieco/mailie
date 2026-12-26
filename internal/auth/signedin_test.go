package auth_test

import (
	"database/sql"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/thehappieco/mailie/internal/auth"
	"github.com/thehappieco/mailie/internal/auth/authtest"
	"github.com/thehappieco/mailie/internal/store"
)

// A sign-in made elsewhere, which an extension of the daemon proved: how old it
// may be, and what ended it since (signedin.go).

// signInStands asks both doors about a person's sign-in at a moment: the one
// asked before an act, with no margin, and the one asked in its write. They must
// answer the same, so a test names one answer.
func signInStands(t *testing.T, users *auth.Users, db *store.Store, userID string, at time.Time, within time.Duration) error {
	t.Helper()
	before := users.RequireSignIn(t.Context(), userID, at, within, 0)
	written := db.Write(t.Context(), func(tx *sql.Tx) error {
		return users.RequireSignInTx(t.Context(), tx, userID, at, within)
	})
	if (before == nil) != (written == nil) || (before != nil && before.Error() != written.Error()) {
		t.Errorf("a sign-in at %s is %v before the act and %v in its write", at, before, written)
	}
	return written
}

// directorySays records what a directory says of a person: when it revoked their
// sessions and when it disabled them, each 0 for never, in microseconds.
func directorySays(t *testing.T, db *store.Store, directory, userID string, revokedUS, disabledUS int64) {
	t.Helper()
	if err := db.Write(t.Context(), func(tx *sql.Tx) error {
		if _, err := store.EnsureDirectoryTx(t.Context(), tx, directory, "g1", 100); err != nil {
			return err
		}
		return store.PutDirectoryPersonTx(t.Context(), tx, store.DirectoryPerson{Issuer: directory, UserID: userID,
			Subject: "subject-of-" + userID, Generation: "g1", Version: 1, Status: "active",
			SessionsRevokedAtUS: revokedUS, DisabledAtUS: disabledUS, AppliedAt: 100})
	}); err != nil {
		t.Fatal(err)
	}
}

func TestASignInOfTheSameSecondAsASignOutEverywhereIsRefused(t *testing.T) {
	users, db, clock := newUsers(t)
	ana := authtest.NewUser(t, db, "ana@example.com", auth.RoleMember)
	signedOut := clock.Truncate(time.Second)
	// The sign-out runs late in its second: a sign-in later in the same second
	// is refused, since the second is all that is kept of either.
	*clock = signedOut.Add(200 * time.Millisecond)
	if err := signInStands(t, users, db, ana.ID, signedOut, 0); err != nil {
		t.Fatalf("a sign-in of a person nothing ever signed out: %v", err)
	}
	if err := users.EndAllSessions(t.Context(), ana.ID); err != nil {
		t.Fatal(err)
	}
	*clock = signedOut.Add(time.Minute)
	for name, tc := range map[string]struct {
		at   time.Time
		want error
	}{
		"a second before":                {signedOut.Add(-time.Second), auth.ErrSignInOld},
		"the same second":                {signedOut, auth.ErrSignInOld},
		"the same second, a little on":   {signedOut.Add(999 * time.Millisecond), auth.ErrSignInOld},
		"the next second":                {signedOut.Add(time.Second), nil},
		"a sign-in that names no moment": {time.Time{}, auth.ErrSignInOld},
	} {
		if err := signInStands(t, users, db, ana.ID, tc.at, 0); !errors.Is(err, tc.want) {
			t.Errorf("%s as the sign-out everywhere: %v, want %v", name, err, tc.want)
		}
	}

	// Asked through an extension for a moment, it counts from that moment.
	asked := signedOut.Add(30 * time.Second)
	if _, moved, err := users.SignOutEverywhereFor(t.Context(), nil, ana.ID, asked); err != nil || !moved {
		t.Fatalf("a sign-out everywhere asked at a moment: moved %v, %v", moved, err)
	}
	if err := signInStands(t, users, db, ana.ID, asked, 0); !errors.Is(err, auth.ErrSignInOld) {
		t.Errorf("a sign-in of the second a sign-out everywhere was asked at: %v, want ErrSignInOld", err)
	}
	if err := signInStands(t, users, db, ana.ID, asked.Add(time.Second), 0); err != nil {
		t.Errorf("a sign-in a second after a sign-out everywhere was asked: %v", err)
	}

	// A person nothing ever ended the sessions of has no moment to be after:
	// a sign-in that names none is still no sign-in.
	bea := authtest.NewUser(t, db, "bea@example.com", auth.RoleMember)
	for _, at := range []time.Time{{}, time.Unix(0, 0)} {
		if err := signInStands(t, users, db, bea.ID, at, 0); !errors.Is(err, auth.ErrSignInOld) {
			t.Errorf("a sign-in at %s, of a person never signed out: %v, want ErrSignInOld", at, err)
		}
	}
}

func TestASignInOfTheSameSecondAsARevocationOrADisableIsRefused(t *testing.T) {
	users, db, clock := newUsers(t)
	second := clock.Truncate(time.Second)
	*clock = second.Add(time.Minute)
	// A directory says its moments in microseconds: the first and the last of
	// a second are both that second's.
	first, last := second.UnixMicro(), second.Add(time.Second-time.Microsecond).UnixMicro()
	earlier := second.Add(-time.Hour).UnixMicro()
	for i, tc := range []struct {
		name              string
		revoked, disabled int64
	}{
		{"revoked as the second began", first, 0},
		{"revoked as the second ended", last, 0},
		{"disabled as the second began", 0, first},
		{"disabled as the second ended", 0, last},
		{"disabled long after a revocation", earlier, first},
		{"revoked long after a disable", first, earlier},
	} {
		person := authtest.NewUser(t, db, fmt.Sprintf("person-%d@example.com", i), auth.RoleMember)
		directorySays(t, db, issuer, person.ID, tc.revoked, tc.disabled)
		// Nor one dated later in the second than the moment was.
		for _, at := range []time.Time{second, second.Add(time.Second - time.Nanosecond)} {
			if err := signInStands(t, users, db, person.ID, at, 0); !errors.Is(err, auth.ErrSignInOld) {
				t.Errorf("%s: a sign-in of that second, at %s, is %v, want ErrSignInOld", tc.name, at, err)
			}
		}
		if err := signInStands(t, users, db, person.ID, second.Add(time.Second), 0); err != nil {
			t.Errorf("%s: a sign-in of the next second is %v", tc.name, err)
		}
	}
}

func TestTheHighestMarkOfEveryDirectoryCounts(t *testing.T) {
	users, db, clock := newUsers(t)
	base := clock.Truncate(time.Second)
	*clock = base.Add(time.Hour)
	at := func(minutes int) time.Time { return base.Add(time.Duration(minutes) * time.Minute) }
	ana := authtest.NewUser(t, db, "ana@example.com", auth.RoleMember)
	bea := authtest.NewUser(t, db, "bea@example.com", auth.RoleMember)
	// What another directory, or the same one, says of somebody else is not
	// Ana's; she signed out everywhere before any of it.
	*clock = at(1)
	if err := users.EndAllSessions(t.Context(), ana.ID); err != nil {
		t.Fatal(err)
	}
	*clock = at(60)
	const other = "https://directory.example.org"
	directorySays(t, db, issuer, ana.ID, at(5).UnixMicro(), 0)
	directorySays(t, db, other, ana.ID, at(2).UnixMicro(), at(9).UnixMicro())
	directorySays(t, db, issuer, bea.ID, at(30).UnixMicro(), at(40).UnixMicro())
	for minutes, want := range map[int]error{
		1: auth.ErrSignInOld, 2: auth.ErrSignInOld, 6: auth.ErrSignInOld, 9: auth.ErrSignInOld, 10: nil, 35: nil,
	} {
		if err := signInStands(t, users, db, ana.ID, at(minutes), 0); !errors.Is(err, want) {
			t.Errorf("Ana's sign-in at minute %d: %v, want %v", minutes, err, want)
		}
	}
	// Her own sign-out, later than every directory's word, is the latest now.
	*clock = at(20)
	if err := users.EndAllSessions(t.Context(), ana.ID); err != nil {
		t.Fatal(err)
	}
	if err := signInStands(t, users, db, ana.ID, at(20), 0); !errors.Is(err, auth.ErrSignInOld) {
		t.Errorf("Ana's sign-in of the second she signed out everywhere: %v, want ErrSignInOld", err)
	}
	if err := signInStands(t, users, db, ana.ID, at(20).Add(time.Second), 0); err != nil {
		t.Errorf("Ana's sign-in after everything that ended her sessions: %v", err)
	}
}

func TestASignInFromTheFutureIsRefusedPastAMinute(t *testing.T) {
	users, db, clock := newUsers(t)
	ana := authtest.NewUser(t, db, "ana@example.com", auth.RoleMember)
	*clock = clock.Truncate(time.Second)
	for _, tc := range []struct {
		ahead time.Duration
		want  error
	}{
		{time.Second, nil}, {time.Minute, nil}, {time.Minute + time.Second, auth.ErrSignInOld}, {24 * time.Hour, auth.ErrSignInOld},
	} {
		// Whatever the age asked: a sign-in of any age is not one of any date.
		for _, within := range []time.Duration{0, auth.StepUpWindow} {
			if err := signInStands(t, users, db, ana.ID, clock.Add(tc.ahead), within); !errors.Is(err, tc.want) {
				t.Errorf("a sign-in %s ahead, asked to be within %s: %v, want %v", tc.ahead, within, err, tc.want)
			}
		}
	}
}

func TestTheMarginIsAskedBeforeTheWorkAndNotInTheWrite(t *testing.T) {
	users, db, clock := newUsers(t)
	ana := authtest.NewUser(t, db, "ana@example.com", auth.RoleMember)
	at := clock.Truncate(time.Second)
	const within, margin = auth.StepUpWindow, 45 * time.Second
	inWrite := func() error {
		return db.Write(t.Context(), func(tx *sql.Tx) error {
			return users.RequireSignInTx(t.Context(), tx, ana.ID, at, within)
		})
	}
	for _, tc := range []struct {
		name          string
		now           time.Time
		before, write error
	}{
		{"just signed in", at, nil, nil},
		{"with exactly the margin left", at.Add(within - margin), nil, nil},
		{"with a millisecond less than the margin left", at.Add(within - margin + time.Millisecond), auth.ErrSignInOld, nil},
		{"with nothing left", at.Add(within), auth.ErrSignInOld, nil},
		{"a millisecond past its age", at.Add(within + time.Millisecond), auth.ErrSignInOld, auth.ErrSignInOld},
		{"a second past its age", at.Add(within + time.Second), auth.ErrSignInOld, auth.ErrSignInOld},
	} {
		*clock = tc.now
		if err := users.RequireSignIn(t.Context(), ana.ID, at, within, margin); !errors.Is(err, tc.before) {
			t.Errorf("%s, before the work: %v, want %v", tc.name, err, tc.before)
		}
		if err := inWrite(); !errors.Is(err, tc.write) {
			t.Errorf("%s, in the write: %v, want %v", tc.name, err, tc.write)
		}
	}
	// A fraction of a second in the sign-in's own time makes it no younger.
	*clock = at.Add(within + 500*time.Millisecond)
	if err := users.RequireSignIn(t.Context(), ana.ID, at.Add(900*time.Millisecond), within, 0); !errors.Is(err, auth.ErrSignInOld) {
		t.Errorf("a sign-in made younger by a fraction of a second: %v, want ErrSignInOld", err)
	}

	// An act that asks no age takes a sign-in of any, margin or none, but
	// never one from before what ended the person's sessions.
	*clock = at.Add(30 * 24 * time.Hour)
	if err := users.RequireSignIn(t.Context(), ana.ID, at, 0, margin); err != nil {
		t.Errorf("a month-old sign-in, for an act that asks no age: %v", err)
	}
	if err := signInStands(t, users, db, ana.ID, at, 0); err != nil {
		t.Errorf("a month-old sign-in, for an act that asks no age: %v", err)
	}
	if err := users.EndAllSessions(t.Context(), ana.ID); err != nil {
		t.Fatal(err)
	}
	if err := signInStands(t, users, db, ana.ID, at, 0); !errors.Is(err, auth.ErrSignInOld) {
		t.Errorf("a month-old sign-in after a sign-out everywhere: %v, want ErrSignInOld", err)
	}
}

func TestASuspendedPersonHasNoSignInThatStands(t *testing.T) {
	users, db, clock := newUsers(t)
	ana := authtest.NewUser(t, db, "ana@example.com", auth.RoleOwner)
	bea := authtest.NewUser(t, db, "bea@example.com", auth.RoleMember)
	at := clock.Truncate(time.Second)
	disabled := at.Add(30 * time.Second)
	*clock = at.Add(time.Minute)
	stands := func(who string, at time.Time) error { return signInStands(t, users, db, who, at, auth.StepUpWindow) }
	if err := stands(bea.ID, at); err != nil {
		t.Fatalf("Bea's sign-in while she is active: %v", err)
	}
	// As a directory's document disables her: suspended, with its moment.
	directorySays(t, db, issuer, bea.ID, 0, disabled.UnixMicro())
	if _, err := users.Suspend(t.Context(), bea.ID); err != nil {
		t.Fatal(err)
	}
	for _, signedIn := range []time.Time{at, disabled.Add(time.Second)} {
		if err := stands(bea.ID, signedIn); !errors.Is(err, auth.ErrUserDisabled) {
			t.Errorf("a suspended person's sign-in: %v, want ErrUserDisabled", err)
		}
	}
	// A resume brings her back, not the sign-in from before: a new one stands.
	if _, err := users.Resume(t.Context(), bea.ID); err != nil {
		t.Fatal(err)
	}
	if err := stands(bea.ID, at); !errors.Is(err, auth.ErrSignInOld) {
		t.Errorf("once resumed, Bea's sign-in from before she was disabled: %v, want ErrSignInOld", err)
	}
	if err := stands(bea.ID, disabled.Add(time.Second)); err != nil {
		t.Errorf("once resumed, Bea's sign-in since: %v", err)
	}

	// Disabled here, or gone, she has none either, and her standing is said
	// before anything of the sign-in.
	if _, err := users.Disable(t.Context(), bea.ID, false); err != nil {
		t.Fatal(err)
	}
	for _, signedIn := range []time.Time{at, disabled.Add(time.Second), {}} {
		if err := stands(bea.ID, signedIn); !errors.Is(err, auth.ErrUserDisabled) {
			t.Errorf("a sign-in of a person disabled here: %v, want ErrUserDisabled", err)
		}
	}
	deletePerson(t, users, db, bea.ID)
	if err := stands(bea.ID, disabled.Add(time.Second)); !errors.Is(err, auth.ErrUserNotFound) {
		t.Errorf("a deleted person's sign-in: %v, want ErrUserNotFound", err)
	}
	if err := stands(ana.ID, at); err != nil {
		t.Errorf("Ana's sign-in, whom nothing touched: %v", err)
	}
}

func TestASignInEndedInTheWriteThatUsesItIsRefusedThere(t *testing.T) {
	// The write's own answer counts: what it reads is what is stored as it
	// writes, not what the reader pool still says of the moment before.
	users, db, clock := newUsers(t)
	ana := authtest.NewUser(t, db, "ana@example.com", auth.RoleMember)
	at := clock.Truncate(time.Second)
	rolledBack := errors.New("not kept")
	err := db.Write(within(t), func(tx *sql.Tx) error {
		if err := users.RequireSignInTx(t.Context(), tx, ana.ID, at, 0); err != nil {
			t.Errorf("before anything ended it: %v", err)
		}
		if _, err := tx.ExecContext(t.Context(), `UPDATE users SET signed_out_everywhere_at = ? WHERE id = ?`,
			at.Unix(), ana.ID); err != nil {
			return err
		}
		if err := users.RequireSignInTx(t.Context(), tx, ana.ID, at, 0); !errors.Is(err, auth.ErrSignInOld) {
			t.Errorf("after its own write signed Ana out everywhere: %v, want ErrSignInOld", err)
		}
		if err := users.RequireSignIn(t.Context(), ana.ID, at, 0, 0); err != nil {
			t.Errorf("outside the write, where nothing is committed: %v", err)
		}
		return rolledBack
	})
	if !errors.Is(err, rolledBack) {
		t.Fatal(err)
	}
}
