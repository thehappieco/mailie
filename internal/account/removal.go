package account

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/thehappieco/mailie/internal/events"
	"github.com/thehappieco/mailie/internal/store"
	"github.com/thehappieco/mailie/internal/workspace"
)

// Removing a mailbox keeps it (migration 0020; docs/workspaces.md, "Removed
// mailboxes").
//
// A removed mailbox stays, with its credentials, folders, messages, drafts,
// sends, key, grants and consent, for RemovedKeptFor, used by nothing
// meanwhile: it is not found by anyone (Get, Visibility), dials nothing and
// refreshes nothing (Registry.Mailbox), syncs nothing and has no reader
// (store.LiveSQL), though whoever would read it once recovered stays
// protected as its last reader until it is deleted for good (workspace's
// last reader). What keys held on it goes at once — what an instance key
// was restricted to and what a workspace key held — and so do the consent
// attempts under way on it; nothing of that comes back. Within those days it
// may be recovered, which clears the removal and pauses its sync until
// someone who may resumes it, where its consent stands (or, for a personal
// mailbox the operator turned off, keeps it held until its person turns it
// on); after them it is deleted for good by the
// hourly sweep (PurgeExpired), or before by whoever may. A mailbox that never
// connected — nothing was ever stored to authenticate with — is deleted for
// good at once instead: there is nothing in it to keep. In a local workspace
// its journal goes with it; in a workspace from another source the deletion
// is journaled, as a removed mailbox's is, since an extension reports that
// workspace's journal elsewhere. Who may do which is the service's: each
// takes a check run in its transaction.
//
// The removal, the recovery and the deletion for good are journaled in the
// transaction that makes them (store.JournalMailboxTx); every reader of a
// mailbox removed but whoever removed it is told.

// RemovedKeptFor is how long a removed mailbox is kept, recoverable, before
// it may be deleted for good: 30 days, on the repository's clock, which the
// schema holds every removal to.
const RemovedKeptFor = 30 * 24 * time.Hour

// Removal is what removing a mailbox did.
type Removal struct {
	AccountID string
	// Purged is a mailbox that never connected, deleted for good at once.
	Purged bool
	// RemovedAt is when a kept mailbox was removed, and PurgeAfter when it
	// may be deleted for good; both zero for one purged.
	RemovedAt  time.Time
	PurgeAfter time.Time
	// Told are the readers given a notice of the removal: everyone who read
	// the mailbox but whoever removed it.
	Told []string
}

// RemoveCheck re-reads, inside the transaction that removes a mailbox, that
// the caller may: neverConnected says the mailbox never connected, which is
// deleted for good at once, and which more people may abandon.
type RemoveCheck func(tx *sql.Tx, neverConnected bool) error

// remove removes a live mailbox, as actor ("usr_…", "key:<prefix>", "cli"),
// after check (nil checks nothing): kept for RemovedKeptFor, or deleted for
// good at once when it never connected. ErrNotFound for a mailbox nobody
// knows, or one already removed. A removal ends the mailbox's pause, and
// withdraws its notices (store.EndPauseTx): a removed mailbox is never
// paused; its recovery pauses it again.
func (r *Repository) remove(ctx context.Context, req *store.Request, id, actor string, check RemoveCheck) (Removal, error) {
	at := r.now().UTC().Truncate(time.Second)
	out := Removal{AccountID: id}
	err := r.store.WriteRequest(ctx, req, id, func(tx *sql.Tx) error {
		var neverConnected, followed bool
		err := tx.QueryRowContext(ctx, `SELECT NOT EXISTS (SELECT 1 FROM credentials c WHERE c.account_id = a.id),
			  EXISTS (SELECT 1 FROM workspaces w WHERE w.id = a.workspace_id AND w.source <> 'local')
			FROM accounts a WHERE a.id = ? AND a.removed_at = 0`, id).Scan(&neverConnected, &followed)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return ErrNotFound
		case err != nil:
			return fmt.Errorf("account: read the mailbox to remove: %w", err)
		}
		if check != nil {
			if err := check(tx, neverConnected); err != nil {
				return err
			}
		}
		if err := store.EndPauseTx(ctx, tx, []string{id}, at.Unix()); err != nil {
			return err
		}
		// Its consent attempts end either way: a redirect that comes back
		// later finds nothing, and the registry stops what it runs for them.
		if _, err := tx.ExecContext(ctx, `DELETE FROM oauth_pending WHERE account_id = ?`, id); err != nil {
			return fmt.Errorf("account: drop the mailbox's pending flows: %w", err)
		}
		if neverConnected {
			// In a workspace from another source the deletion is journaled,
			// as one of a mailbox removed first would be, for an extension
			// to report; in a local one nothing of it is kept.
			out.Purged = true
			_, err := purgeTx(ctx, tx, []string{id}, purge{forget: !followed, actor: actor, at: at})
			return err
		}
		// Read before the removal: a removed mailbox has no reader.
		readers, err := store.MailboxReadersTx(ctx, tx, id)
		if err != nil {
			return err
		}
		out.RemovedAt, out.PurgeAfter = at, at.Add(RemovedKeptFor)
		if _, err := tx.ExecContext(ctx, `UPDATE accounts SET removed_at = ?, removed_by = ?, purge_after = ?,
			  updated_at = ? WHERE id = ? AND removed_at = 0`,
			at.Unix(), actor, out.PurgeAfter.Unix(), at.Unix(), id); err != nil {
			return fmt.Errorf("account: remove: %w", err)
		}
		// What keys held on it goes now, and never comes back with a
		// recovery: an instance key restricted to it alone is revoked first,
		// since one restricted to nothing reaches every operator mailbox; a
		// carried-over key that held nothing else is revoked by the schema.
		if err := revokeKeysLimitedToTx(ctx, tx, []string{id}, at.Unix()); err != nil {
			return err
		}
		for _, step := range []struct{ what, query string }{
			{"take it from the keys restricted to it", `DELETE FROM api_key_accounts WHERE account_id = ?`},
			{"take it from the keys that held it", `DELETE FROM key_access WHERE account_id = ?`},
		} {
			if _, err := tx.ExecContext(ctx, step.query, id); err != nil {
				return fmt.Errorf("account: remove: %s: %w", step.what, err)
			}
		}
		if _, _, err := store.JournalMailboxTx(ctx, tx, store.MailboxEvent{
			Kind: store.MailboxRemoved, AccountID: id, Actor: actor, At: at.Unix(),
		}, readers, true); err != nil {
			return err
		}
		for _, userID := range readers {
			if userID != actor {
				out.Told = append(out.Told, userID)
			}
		}
		return nil
	}, func() store.RequestOutcome { return store.RequestOutcome{Changed: true, Purged: out.Purged} })
	if err != nil {
		return Removal{}, err
	}
	r.committed(nil, id)
	return out, nil
}

// recoverRemoved recovers a removed mailbox, as actor, after check (nil
// checks nothing): its removal is cleared and its sync paused
// (sync_paused_at, by actor) until someone who may resumes it, with whatever
// index it kept, where its consent stands (store.ConsentStandsSQL), and off
// otherwise; a hold the operator's turn-off put on a personal one is kept.
// It comes back with everything it kept — credentials, index, key, consent,
// and its readers who still qualify — and without what keys held on it; one
// removed while it waited to be authorized again says that it still has to be
// (ReasonExpired). ErrNotFound for a mailbox nobody knows,
// ErrNotRemoved for a live one, ErrRemovalOver once its 30 days are over,
// workspace.ErrClosed in a closed team, and ErrNoReaderLeft for a team
// mailbox nobody who could read it is left to read, now or once resumed. It
// returns the mailbox as its transaction left it, so that nothing is read
// once it committed.
func (r *Repository) recoverRemoved(ctx context.Context, req *store.Request, id, actor string,
	check func(*sql.Tx) error,
) (Account, error) {
	at := r.now().UTC().Truncate(time.Second)
	var (
		out Account
		evs []events.Event
	)
	err := r.store.WriteRequest(ctx, req, id, func(tx *sql.Tx) error {
		var (
			workspaceID, kind     string
			removedAt, purgeAfter int64
		)
		err := tx.QueryRowContext(ctx, `SELECT a.workspace_id, w.kind, a.removed_at, a.purge_after
			FROM accounts a JOIN workspaces w ON w.id = a.workspace_id WHERE a.id = ?`, id).
			Scan(&workspaceID, &kind, &removedAt, &purgeAfter)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return ErrNotFound
		case err != nil:
			return fmt.Errorf("account: read the removed mailbox: %w", err)
		case removedAt == 0:
			return ErrNotRemoved
		}
		if check != nil {
			if err := check(tx); err != nil {
				return err
			}
		}
		if purgeAfter <= at.Unix() {
			return ErrRemovalOver
		}
		if err := workspace.RequireOpenTx(ctx, tx, workspaceID); err != nil {
			return err
		}
		// Paused where its consent stands and nothing holds it, whatever
		// index it kept; off otherwise, its index gone with the turn-off or
		// the withdrawal; a hold the operator's turn-off put on it is kept.
		pauses := `sync_held_at = 0 AND ` + store.ConsentStandsSQL("accounts")
		//nolint:gosec // G202: ConsentStandsSQL is built from constants alone; nothing is interpolated
		if _, err := tx.ExecContext(ctx, `UPDATE accounts SET removed_at = 0, removed_by = '', purge_after = 0,
			  sync_paused_at = CASE WHEN `+pauses+` THEN ?1 ELSE 0 END,
			  sync_paused_by = CASE WHEN `+pauses+` THEN ?2 ELSE '' END,
			  updated_at = ?1
			WHERE id = ?3 AND removed_at <> 0`, at.Unix(), actor, id); err != nil {
			return fmt.Errorf("account: recover: %w", err)
		}
		// An authorization it waited for when it was removed ended with the
		// removal, and nothing else would ever say so.
		if _, evs, err = store.EndInterruptedTx(ctx, tx, []string{id}, at); err != nil {
			return err
		}
		// A team mailbox syncs for its readers, and read passes only from
		// someone who reads it: with none left, it is deleted for good and
		// linked again instead. One a suspended person would read once
		// resumed waits for them, as a live one does: it stays paused, and
		// is resumed only once someone reads it.
		if workspace.Kind(kind) == workspace.KindTeam {
			readable, err := workspace.HasReaderTx(ctx, tx, id)
			if err == nil && !readable {
				readable, err = workspace.AwaitsReaderTx(ctx, tx, id)
			}
			switch {
			case err != nil:
				return err
			case !readable:
				return ErrNoReaderLeft
			}
		}
		// Told it was removed, its readers need not be told any longer.
		if _, err := tx.ExecContext(ctx, `DELETE FROM notices WHERE event_seq IN
			(SELECT seq FROM mailbox_events WHERE account_id = ? AND kind = ?)`, id, string(store.MailboxRemoved)); err != nil {
			return fmt.Errorf("account: recover: withdraw the removal's notices: %w", err)
		}
		readers, err := store.MailboxReadersTx(ctx, tx, id)
		if err != nil {
			return err
		}
		_, _, err = store.JournalMailboxTx(ctx, tx, store.MailboxEvent{
			Kind: store.MailboxRecovered, AccountID: id, Actor: actor, At: at.Unix(),
		}, readers, false)
		if err != nil {
			return err
		}
		out, err = scanAccount(tx.QueryRowContext(ctx, `SELECT `+accountColumns+` FROM accounts WHERE id = ?`, id))
		return err
	}, func() store.RequestOutcome { return store.RequestOutcome{Changed: true} })
	if err != nil {
		return Account{}, err
	}
	r.committed(evs, id)
	return out, nil
}

// purgeRemoved deletes a removed mailbox for good, as actor, after check (nil
// checks nothing), journaled: what its owner, or the operator, decides before
// its 30 days are over. ErrNotFound for a mailbox nobody knows, ErrNotRemoved
// for a live one: removing comes first. A request (nil records nothing)
// deletes only the removal it could have been asked of: one made at or after
// the second it was first asked is a mailbox recovered and removed again
// since, which keeps everything it kept, and whatever was given on it while
// it was live again — its team's agreement, a grant's raise, its index
// (store.ErrSetSince). Nothing is given on a removed mailbox, so its removal
// is the one moment to compare.
func (r *Repository) purgeRemoved(ctx context.Context, req *store.Request, id, actor string, check func(*sql.Tx) error,
	revoke bool,
) ([]grantToRevoke, error) {
	at := r.now()
	var grants []grantToRevoke
	err := r.store.WriteRequest(ctx, req, id, func(tx *sql.Tx) error {
		var removedAt int64
		err := tx.QueryRowContext(ctx, `SELECT removed_at FROM accounts WHERE id = ?`, id).Scan(&removedAt)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return ErrNotFound
		case err != nil:
			return fmt.Errorf("account: read the removed mailbox: %w", err)
		case removedAt == 0:
			return ErrNotRemoved
		}
		if check != nil {
			if err := check(tx); err != nil {
				return err
			}
		}
		if req.WidenedSince(removedAt) {
			return store.ErrSetSince
		}
		if revoke {
			if grants, err = r.grantsToRevokeTx(ctx, tx, []string{id}); err != nil {
				return err
			}
		}
		_, err = purgeTx(ctx, tx, []string{id}, purge{actor: actor, at: at})
		return err
	}, func() store.RequestOutcome { return store.RequestOutcome{Changed: true} })
	if err != nil {
		forgetGrants(grants)
		return nil, err
	}
	r.committed(nil, id)
	return grants, nil
}

// ExpiredRemoved lists the removed mailboxes whose 30 days are over at now:
// what the sweep deletes for good. Never one early, and whatever its
// workspace: a closed team's removed mailboxes go as every other.
func (r *Repository) ExpiredRemoved(ctx context.Context, now time.Time) ([]string, error) {
	rows, err := r.store.Reader().QueryContext(ctx, `SELECT id FROM accounts
		WHERE removed_at <> 0 AND purge_after <= ? ORDER BY purge_after, id`, now.Unix())
	if err != nil {
		return nil, fmt.Errorf("account: list the removed mailboxes to delete: %w", err)
	}
	//nolint:errcheck // read-only query
	defer func() { _ = rows.Close() }()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("account: list the removed mailboxes to delete: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("account: list the removed mailboxes to delete: %w", err)
	}
	return ids, nil
}

// purgeExpired deletes one removed mailbox for good if its 30 days are over
// at now, journaled as the sweep's, and reports whether it did: one recovered
// meanwhile, or already gone, is left alone.
func (r *Repository) purgeExpired(ctx context.Context, id string, now time.Time, revoke bool) (bool, []grantToRevoke, error) {
	purged := false
	var grants []grantToRevoke
	err := r.store.Write(ctx, func(tx *sql.Tx) error {
		var due bool
		err := tx.QueryRowContext(ctx, `SELECT removed_at <> 0 AND purge_after <= ? FROM accounts WHERE id = ?`,
			now.Unix(), id).Scan(&due)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return nil
		case err != nil:
			return fmt.Errorf("account: read the removed mailbox: %w", err)
		case !due:
			return nil
		}
		purged = true
		if revoke {
			if grants, err = r.grantsToRevokeTx(ctx, tx, []string{id}); err != nil {
				return err
			}
		}
		_, err = purgeTx(ctx, tx, []string{id}, purge{actor: store.ActorSweep, at: now})
		return err
	})
	if err != nil || !purged {
		forgetGrants(grants)
		return false, nil, err
	}
	r.committed(nil, id)
	return true, grants, nil
}

// GetRemoved reads one removed mailbox: a live one, or one nobody knows, is
// ErrNotFound. Only what asks for a removed mailbox by name reads it:
// listing, recovering and deleting the removed ones.
func (r *Repository) GetRemoved(ctx context.Context, id string) (Account, error) {
	row := r.store.Reader().QueryRowContext(ctx,
		`SELECT `+accountColumns+` FROM accounts WHERE id = ? AND removed_at <> 0`, id)
	a, err := scanAccount(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Account{}, ErrNotFound
	}
	return a, err
}

// RemovedScope is whose removed mailboxes a caller may list, built by
// internal/service and turned into SQL here.
type RemovedScope struct {
	// UserID sees the removed mailboxes of the open workspaces they are an
	// active owner of, their personal one included.
	UserID string
	// Operator sees every workspace's, to delete one for good when its
	// person asks the operator to erase it.
	Operator bool
	// Workspace narrows to one workspace's; empty is every one.
	Workspace string
}

// RemovedAccount is a removed mailbox as its owners see it.
type RemovedAccount struct {
	Account
	// IndexKept is an index it keeps: recovered, it catches up from it.
	IndexKept bool
	// Readers is how many people would read it again once recovered
	// (store.KeptReaderSQL).
	Readers int
	// NoReader is a team mailbox nobody would read once recovered, a
	// suspended person who would once resumed aside
	// (store.KeptSuspendedReaderSQL), whom it waits for: it is not
	// recovered.
	NoReader bool
}

// ListRemoved lists the removed mailboxes scope may see, the oldest removal
// first. A scope naming nobody sees nothing.
func (r *Repository) ListRemoved(ctx context.Context, scope RemovedScope) ([]RemovedAccount, error) {
	return listRemoved(ctx, r.store.Reader(), scope)
}

// ListVisibleAndRemoved is ListVisible and ListRemoved read in one read
// transaction: a mailbox removed or recovered meanwhile is in exactly one of
// the two lists, never in both and never in neither.
func (r *Repository) ListVisibleAndRemoved(ctx context.Context, v Visibility, scope RemovedScope) ([]Account, []RemovedAccount, error) {
	return r.listVisibleAndRemoved(ctx, v, scope, nil)
}

// listVisibleAndRemoved is ListVisibleAndRemoved, with meanwhile, when set,
// run between the two reads: only a test of what a write there does sets it.
func (r *Repository) listVisibleAndRemoved(ctx context.Context, v Visibility, scope RemovedScope,
	meanwhile func(),
) ([]Account, []RemovedAccount, error) {
	tx, err := r.store.ReadTx(ctx)
	if err != nil {
		return nil, nil, fmt.Errorf("account: list: %w", err)
	}
	//nolint:errcheck // a read transaction: nothing to keep
	defer func() { _ = tx.Rollback() }()
	live, err := listVisible(ctx, tx, v)
	if err != nil {
		return nil, nil, err
	}
	if meanwhile != nil {
		meanwhile()
	}
	removed, err := listRemoved(ctx, tx, scope)
	if err != nil {
		return nil, nil, err
	}
	return live, removed, nil
}

// listRemoved is ListRemoved on q.
func listRemoved(ctx context.Context, q queryer, scope RemovedScope) ([]RemovedAccount, error) {
	where, args := "accounts.removed_at <> 0", []any(nil)
	switch {
	case scope.Operator:
	case scope.UserID != "":
		where += ` AND EXISTS (SELECT 1 FROM workspace_members m JOIN users u ON u.id = m.user_id
		           WHERE m.workspace_id = accounts.workspace_id AND m.user_id = ? AND m.status = 'active'
		             AND m.role = 'owner' AND u.status = 'active' AND ` + store.OpenWorkspaceSQL("accounts.workspace_id") + `)`
		args = append(args, scope.UserID)
	default:
		return nil, nil
	}
	if scope.Workspace != "" {
		where += ` AND accounts.workspace_id = ?`
		args = append(args, scope.Workspace)
	}
	//nolint:gosec // G202: built from constants and the rule's fragments; every value is bound
	rows, err := q.QueryContext(ctx, `SELECT `+accountColumns+`,
		  EXISTS (SELECT 1 FROM folders f WHERE f.account_id = accounts.id),
		  (SELECT count(*) FROM mailbox_access g WHERE g.account_id = accounts.id AND `+store.KeptReaderSQL("g")+`),
		  EXISTS (SELECT 1 FROM workspaces w WHERE w.id = accounts.workspace_id AND w.kind = 'team')
		    AND NOT EXISTS (SELECT 1 FROM mailbox_access g WHERE g.account_id = accounts.id
		                     AND (`+store.KeptReaderSQL("g")+` OR `+store.KeptSuspendedReaderSQL("g")+`))
		  FROM accounts WHERE `+where+` ORDER BY removed_at, id`, args...)
	if err != nil {
		return nil, fmt.Errorf("account: list the removed mailboxes: %w", err)
	}
	//nolint:errcheck // read-only query
	defer func() { _ = rows.Close() }()
	var out []RemovedAccount
	for rows.Next() {
		var ra RemovedAccount
		ra.Account, err = scanAccount(removedRow{rows: rows, extra: []any{&ra.IndexKept, &ra.Readers, &ra.NoReader}})
		if err != nil {
			return nil, err
		}
		out = append(out, ra)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("account: list the removed mailboxes: %w", err)
	}
	return out, nil
}

// removedRow scans an account's columns and then the extra ones a listing
// of removed mailboxes adds.
type removedRow struct {
	rows  *sql.Rows
	extra []any
}

func (r removedRow) Scan(dest ...any) error { return r.rows.Scan(append(dest, r.extra...)...) }

// Remove removes a mailbox, as actor ("usr_…", "key:<prefix>", "cli"), after
// check, which the service re-reads who may in (nil checks nothing): kept
// for RemovedKeptFor, recoverable, or deleted for good at once when it never
// connected. Once that has committed, the registry lets go of everything it
// holds for it: a consent attempt still waiting, whose listener would still
// take a redirect and say something about it, its token source and its
// cached mailbox.
func (r *Registry) Remove(ctx context.Context, accountID, actor string, check RemoveCheck) (Removal, error) {
	return r.RemoveFor(ctx, nil, accountID, actor, check)
}

// RemoveFor is Remove as a request an extension carries for a person decides
// it (store.Request): recorded in the removal's transaction. A nil request is
// Remove.
func (r *Registry) RemoveFor(ctx context.Context, req *store.Request, accountID, actor string, check RemoveCheck) (Removal, error) {
	removal, err := r.repo.remove(ctx, req, accountID, actor, check)
	if err != nil {
		return Removal{}, err
	}
	r.stopWaiting(accountID)
	r.forget(accountID)
	return removal, nil
}

// Recover recovers a removed mailbox, as actor, after check (nil checks
// nothing), and returns it as the recovery left it: live again, its sync
// paused until someone who may resumes it (or off, where its consent is off,
// or held, where the operator's turn-off holds a personal one). An error is
// always a recovery that did not happen: nothing is read once it committed.
// See recoverRemoved for what refuses it.
func (r *Registry) Recover(ctx context.Context, accountID, actor string, check func(*sql.Tx) error) (Account, error) {
	return r.RecoverFor(ctx, nil, accountID, actor, check)
}

// RecoverFor is Recover as a request an extension carries for a person
// decides it (store.Request): recorded in the recovery's transaction. A nil
// request is Recover.
func (r *Registry) RecoverFor(ctx context.Context, req *store.Request, accountID, actor string,
	check func(*sql.Tx) error,
) (Account, error) {
	return r.repo.recoverRemoved(ctx, req, accountID, actor, check)
}

// Purge deletes a removed mailbox for good, as actor, after check (nil checks
// nothing), journaled. A live one is ErrNotRemoved: it is removed first. Its
// Google grant is revoked once that commits (revoke.go).
func (r *Registry) Purge(ctx context.Context, accountID, actor string, check func(*sql.Tx) error) error {
	return r.PurgeFor(ctx, nil, accountID, actor, check)
}

// PurgeFor is Purge as a request an extension carries for a person decides
// it (store.Request): recorded in the deletion's transaction; the Google
// grant's revocation after the commit is not part of it. A mailbox removed
// at or after the second the request was first asked was recovered and
// removed again since, and is not deleted (store.ErrSetSince). A nil request
// is Purge.
func (r *Registry) PurgeFor(ctx context.Context, req *store.Request, accountID, actor string, check func(*sql.Tx) error) error {
	grants, err := r.repo.purgeRemoved(ctx, req, accountID, actor, check, r.revokes())
	if err != nil {
		return err
	}
	r.stopWaiting(accountID)
	r.forget(accountID)
	r.revokeGrants(ctx, grants)
	return nil
}

// PurgeExpired deletes for good every removed mailbox whose 30 days are over
// at now, one transaction each, journaled as the sweep's, its Google grant
// revoked once that commits (revoke.go), and returns those it deleted; perMailbox, when not nil, is told each once its transaction has
// committed. A failure stops it, with what it deleted until then: the next
// sweep goes on.
func (r *Registry) PurgeExpired(ctx context.Context, now time.Time, perMailbox func(accountID string)) ([]string, error) {
	ids, err := r.repo.ExpiredRemoved(ctx, now)
	if err != nil {
		return nil, err
	}
	var purged []string
	for _, id := range ids {
		done, grants, err := r.repo.purgeExpired(ctx, id, now, r.revokes())
		if err != nil {
			return purged, err
		}
		if !done {
			continue
		}
		r.stopWaiting(id)
		r.forget(id)
		r.revokeGrants(ctx, grants)
		purged = append(purged, id)
		if perMailbox != nil {
			perMailbox(id)
		}
	}
	return purged, nil
}
