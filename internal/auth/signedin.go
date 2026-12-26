package auth

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// A sign-in made elsewhere: an extension of the daemon proved, by its own
// means, that a person signed in at a moment, and asks for one act of theirs
// on that proof alone, with no session here and no step-up. What ends a
// session cannot end such a proof, so each act compares it with the moments
// kept here of what ended the person's sessions.

// ErrSignInOld is a sign-in made elsewhere that no longer proves enough: older
// than the act takes, not after the last thing that ended the person's
// sessions, or dated ahead of this server's clock by more than it may be. It
// says not which: the way back is the same, signing in again.
var ErrSignInOld = errors.New("auth: the sign-in is too old, or not after what ended this person's sessions")

// signInAhead is how far ahead of this server's clock a sign-in made elsewhere
// may be dated: another server's clock wrote it. freshStepUp gives a step-up
// none of it, so it does not judge one of these.
const signInAhead = time.Minute

// RequireSignIn refuses, with ErrSignInOld, a person's sign-in made elsewhere
// at a moment, unless it still stands: after their last sign-out everywhere
// (users.signed_out_everywhere_at) and after the last moment any directory
// followed here revoked their sessions or disabled them (directory_people),
// whichever of them all is the latest. A directory's own row counts whatever
// its issuer: taking the highest of every row is never the laxer reading. The
// moments are compared in whole seconds, as a session's start is
// (RevokeSessionsStartedBeforeTx), and a sign-in of the same second is
// refused: nothing says which of the two came first. What else ends sessions
// here is not compared: a recovery, a password change and a reset, whose moments
// are kept (users.password_changed_at, key_replaced_at), and, once lifted, a
// disable here or a suspension no directory said, which leave none.
//
// within is how old the sign-in may be, 0 for any age. margin is for an act
// that writes only once something slow is over, at most margin from now: the
// sign-in must still be recent then, or the act is refused before it starts
// rather than after the slow part. The write asks again in its transaction
// (RequireSignInTx), with no margin, and that is the answer that counts.
//
// A person deleted is ErrUserNotFound, and one disabled here or suspended
// ErrUserDisabled, whatever their sign-in: their standing is asked first.
func (u *Users) RequireSignIn(ctx context.Context, userID string, at time.Time, within, margin time.Duration) error {
	return requireSignInOn(ctx, u.store.Reader(), userID, at, u.now(), within, margin)
}

// RequireSignInTx is RequireSignIn inside the caller's transaction, where what
// the sign-in stands for is written: what ended the person's sessions while
// the act ran is seen there, and nothing can end them between this read and
// the commit. There is no slow part left, so no margin.
func (u *Users) RequireSignInTx(ctx context.Context, tx *sql.Tx, userID string, at time.Time, within time.Duration) error {
	return requireSignInOn(ctx, tx, userID, at, u.now(), within, 0)
}

func requireSignInOn(ctx context.Context, q rowQuerier, userID string, at, now time.Time, within, margin time.Duration) error {
	var (
		status                       string
		suspended, signedOut, markUS int64
	)
	// The directories' moments are microseconds, kept as the highest ever
	// said (migration 0022); the sign-out's is whole seconds (0027).
	err := q.QueryRowContext(ctx, `SELECT u.status, u.suspended_at, u.signed_out_everywhere_at,
		       coalesce((SELECT max(max(p.sessions_revoked_at_us, p.disabled_at_us))
		                   FROM directory_people p WHERE p.user_id = u.id), 0)
		  FROM users u WHERE u.id = ?1`, userID).Scan(&status, &suspended, &signedOut, &markUS)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return ErrUserNotFound
	case err != nil:
		return fmt.Errorf("auth: read what a sign-in is held to: %w", err)
	case status != userActive || suspended != 0:
		return ErrUserDisabled
	}
	if at.Sub(now) > signInAhead {
		return ErrSignInOld
	}
	// Whole seconds from here on, the sign-in's own rounded down, so a
	// fraction of one never makes it later than what it is compared with.
	// Both moments are 0 for a person nothing ever ended the sessions of,
	// which refuses a sign-in that names no time.
	second := at.Unix()
	if second <= signedOut || second <= markUS/1_000_000 {
		return ErrSignInOld
	}
	if within != 0 && now.Add(max(margin, 0)).Sub(time.Unix(second, 0)) > within {
		return ErrSignInOld
	}
	return nil
}
