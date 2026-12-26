package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/thehappieco/mailie/internal/events"
)

// ReasonAttemptExpired is the state_reason of a mailbox whose consent attempt
// ended with nothing to say how: it ran out of time, a stop of the daemon cut
// it off, or it went with whoever started it (account.ReasonExpired).
const ReasonAttemptExpired = "the authorization attempt expired"

// AttemptsOf names the consent attempts under way (oauth_pending) a change
// ends: the ones a person started, the ones on a workspace's mailboxes, or a
// person's on some of either. Every field set narrows them.
type AttemptsOf struct {
	// StartedBy is the person who started them; empty is anyone, an instance
	// key included.
	StartedBy string
	// Workspace is the workspace their mailboxes are of; empty is any.
	Workspace string
	// Mailbox is the one mailbox they are on; empty is any.
	Mailbox string
}

// Attempt is one consent attempt: the mailbox it is on and its OAuth state,
// which tells it apart from another on the same mailbox.
type Attempt struct {
	AccountID string
	State     string
}

// EndedAttempts is what ending consent attempts did.
type EndedAttempts struct {
	// Dropped are the attempts whose rows went, which whoever runs something
	// for one stops.
	Dropped []Attempt
	// Mailboxes are the ones that waited for one of them, and say now that
	// they have to be authorized again.
	Mailboxes []string
	// Events journal that, one per mailbox, for the caller to publish once
	// its transaction committed.
	Events []events.Event
}

// ErrNoAttemptsNamed is EndAttemptsTx asked to end the attempts of nobody and
// on nothing, which would be every attempt there is.
var ErrNoAttemptsNamed = errors.New("store: ending consent attempts needs the person, the workspace or the mailbox they are of")

// EndAttemptsTx ends, inside the caller's transaction, the consent attempts
// of names: their rows go, so a redirect that comes back later finds nothing
// to take, and each mailbox that waited for one stops waiting
// (EndInterruptedTx). It goes with every change that takes from whoever
// started an attempt what finishing it needs: the person disabled, suspended
// or deleted, leaving the team, no longer administering it or no longer
// managing the mailbox, the team closing. It is one statement for the two
// packages that do it, internal/account and internal/workspace, which cannot
// import it, as EndLinksTx is for the links at the provider.
//
// It is allowed in a closed team, in the transaction that closes it and in
// one that ends a membership there later: a mailbox that says its
// authorization is over gives nobody anything, which is all a closed team
// refuses (migration 0019).
func EndAttemptsTx(ctx context.Context, tx *sql.Tx, names AttemptsOf, at time.Time) (EndedAttempts, error) {
	if names == (AttemptsOf{}) {
		return EndedAttempts{}, ErrNoAttemptsNamed
	}
	dropped, err := dropAttemptsTx(ctx, tx, names)
	if err != nil || len(dropped) == 0 {
		return EndedAttempts{}, err
	}
	out := EndedAttempts{Dropped: dropped}
	of := make([]string, 0, len(dropped))
	for _, a := range dropped {
		of = append(of, a.AccountID)
	}
	if out.Mailboxes, out.Events, err = EndInterruptedTx(ctx, tx, of, at); err != nil {
		return EndedAttempts{}, err
	}
	return out, nil
}

// dropAttemptsTx deletes the rows of the attempts names names, and returns
// them.
func dropAttemptsTx(ctx context.Context, tx *sql.Tx, names AttemptsOf) ([]Attempt, error) {
	rows, err := tx.QueryContext(ctx, `DELETE FROM oauth_pending
		WHERE (?1 = '' OR owner_user_id = ?1) AND (?2 = '' OR account_id = ?2)
		  AND (?3 = '' OR account_id IN (SELECT id FROM accounts WHERE workspace_id = ?3))
		RETURNING account_id, state`, names.StartedBy, names.Mailbox, names.Workspace)
	if err != nil {
		return nil, fmt.Errorf("store: end the consent attempts: %w", err)
	}
	//nolint:errcheck // read to the end below; a close failure changes nothing
	defer func() { _ = rows.Close() }()
	var out []Attempt
	for rows.Next() {
		var a Attempt
		if err := rows.Scan(&a.AccountID, &a.State); err != nil {
			return nil, fmt.Errorf("store: end the consent attempts: %w", err)
		}
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: end the consent attempts: %w", err)
	}
	return out, nil
}

// EndInterruptedTx moves to error (ReasonAttemptExpired), inside the caller's
// transaction, each live mailbox of ids, or every one there is when ids is
// nil, that connected once, waits in pending_auth and has no attempt open:
// nothing else would ever move it. It returns the ones it moved and their
// account.state events, for the caller to publish once it committed. One that
// never connected is left as it is — added by its address, that is how it
// looks before anybody starts an attempt — and so is a removed one, whose
// recovery says it.
//
// An attempt already taken has no row while it finishes, so its mailbox may
// say this meanwhile: one that then works makes it active whatever it said,
// and one that fails leaves it saying that it has to be authorized again.
func EndInterruptedTx(ctx context.Context, tx *sql.Tx, ids []string, at time.Time) ([]string, []events.Event, error) {
	among := any(nil)
	if ids != nil {
		list, err := json.Marshal(ids)
		if err != nil {
			return nil, nil, fmt.Errorf("store: encode ids: %w", err)
		}
		among = string(list)
	}
	const from, to = "pending_auth", "error"
	rows, err := tx.QueryContext(ctx, `UPDATE accounts AS a
		   SET state = ?1, state_reason = ?2, state_changed_at = ?3, updated_at = ?3
		 WHERE a.state = ?4 AND a.removed_at = 0
		   AND (?5 IS NULL OR a.id IN (SELECT value FROM json_each(?5)))
		   AND EXISTS (SELECT 1 FROM credentials c WHERE c.account_id = a.id)
		   AND NOT EXISTS (SELECT 1 FROM oauth_pending p WHERE p.account_id = a.id)
		RETURNING id`, to, ReasonAttemptExpired, at.Unix(), from, among)
	if err != nil {
		return nil, nil, fmt.Errorf("store: end the interrupted attempts: %w", err)
	}
	//nolint:errcheck // read to the end below; a close failure changes nothing
	defer func() { _ = rows.Close() }()
	var ended []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, nil, fmt.Errorf("store: end the interrupted attempts: %w", err)
		}
		ended = append(ended, id)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("store: end the interrupted attempts: %w", err)
	}
	evs := make([]events.Event, 0, len(ended))
	for _, id := range ended {
		ev, err := events.New(events.TypeAccountState, id, at, AccountState{
			AccountID: id, State: to, Previous: from, Reason: ReasonAttemptExpired,
		})
		if err != nil {
			return nil, nil, err
		}
		evs = append(evs, ev)
	}
	evs, err = events.AppendTx(ctx, tx, evs)
	return ended, evs, err
}
