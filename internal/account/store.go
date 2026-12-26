// Package account owns the mailboxes this server knows about: registering
// them, collecting consent, keeping their credentials sealed, and handing the
// rest of the server a provider.Mailbox it can use.
//
// The credentials are the reason this is a package rather than a table. An
// OAuth grant is not a value that sits still: Microsoft rotates the refresh
// token on every use, both providers expire access tokens hourly, and a grant
// can die between one connection and the next. Everything here exists to make
// those transitions survivable — a refreshed token written down before it is
// used, a rejected login retried once with a fresh token, and a genuinely dead
// grant reported as something only a person can fix.
package account

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/oauth2"

	"github.com/thehappieco/mailie/internal/events"
	"github.com/thehappieco/mailie/internal/provider"
	"github.com/thehappieco/mailie/internal/secrets"
	"github.com/thehappieco/mailie/internal/store"
	"github.com/thehappieco/mailie/internal/workspace"
)

// State is where an account stands.
type State string

const (
	// StatePendingAuth is an account created but not yet authorised.
	StatePendingAuth State = "pending_auth"
	// StateActive is an account the daemon is syncing.
	StateActive State = "active"
	// StateNeedsReauth is an account whose grant is gone. Only a person can
	// fix it, so the workers stop rather than retry.
	StateNeedsReauth State = "needs_reauth"
	// StateDisabled is an account switched off deliberately.
	StateDisabled State = "disabled"
	// StateError is an account failing for a reason that may pass.
	StateError State = "error"
)

// PersonInitialDays is how far back the first sync of a mailbox of a personal
// workspace or of a team reaches: the last 90 days, as the text its consent
// was given to says. The service refuses anything else from a person, and the
// sync engine uses it for every mailbox but the operator's whatever the row
// holds.
const PersonInitialDays = 90

// Account is one mailbox this server knows about.
type Account struct {
	ID          string
	Email       string
	DisplayName string
	Provider    provider.Kind
	AuthKind    string // oauth2 | password
	IMAPHost    string
	IMAPPort    int
	SMTPHost    string
	SMTPPort    int
	SMTPTLS     string // implicit | starttls
	LoginUser   string
	Tenant      string

	// WorkspaceID is the workspace the mailbox belongs to, which never
	// changes. Create puts a person's mailbox in their personal workspace,
	// and one an instance key creates in the operator workspace, unless it
	// names another.
	WorkspaceID string
	// OwnerUserID is the person whose mailbox it is: set exactly for a
	// mailbox of a personal workspace, to that workspace's person, whose own
	// consent it syncs under. Empty for a team's mailbox, which belongs to
	// the team, and for the operator's. Create sets it from the workspace.
	OwnerUserID string
	// LinkedBy is who linked the mailbox, for attribution only: "usr_…",
	// "key:<prefix>" or "cli"; empty once that person is deleted. Create
	// records it, or the linker when it is empty.
	LinkedBy string
	// SyncConsent is the mailbox's own consent to sync: a team mailbox's,
	// given by an owner or an admin on its workspace's behalf, or the
	// operator's switch for an operator mailbox. Zero for a personal mailbox.
	// Create records it, at the time of its own transaction, for a team
	// mailbox linked with the workspace's consent (any non-zero At), and
	// refuses it anywhere else.
	SyncConsent store.MailboxConsent
	// OAuthClient is which registration issued the stored grant, "installed"
	// or "web": a refresh token only works with the client it came from.
	OAuthClient string

	SyncTier         string
	SyncTierResolved string
	SaveSentCopy     bool
	// InitialDays is how far back the first sync reaches, in days; zero or
	// less is everything. Only a mailbox nobody owns may have anything but
	// PersonInitialDays: a person's is synced that far back whatever this
	// says.
	InitialDays     int
	FolderOverrides map[string]string

	State       State
	StateReason string

	LastOKAt            time.Time
	LastError           string
	ConsecutiveFailures int
	NextRetryAt         time.Time

	CreatedAt time.Time
	UpdatedAt time.Time

	// RemovedAt is when the mailbox was removed, zero while it is live
	// (migration 0020): a removed mailbox is kept, used by nothing, until it
	// is recovered or deleted for good, at PurgeAfter at the latest by the
	// hourly sweep. RemovedBy is who removed it, "usr_…", "key:<prefix>" or
	// "cli"; empty once that person is deleted. Only what asks for a removed
	// mailbox by name reads one (GetRemoved, ListRemoved).
	RemovedAt  time.Time
	RemovedBy  string
	PurgeAfter time.Time
	// SyncHeldAt is when a personal mailbox's sync was held, zero when it is
	// not: nothing of it syncs until its person turns it on again. Since
	// migration 0025 only the operator's turn-off holds (store.StopSync); a
	// hold 0025 could not attribute to a recovery stays too, over no index.
	SyncHeldAt time.Time
	// SyncPausedAt is when the mailbox's sync was paused, zero when it is not
	// (migration 0025): by someone who may, or by a recovery. Nothing new is
	// indexed and its index stays usable until it is resumed. SyncPausedBy
	// is who paused it, or recovered it: "usr_…", "key:<prefix>" or "cli";
	// empty once that person is deleted, and for a pause migration 0025 made
	// of a recovery's hold.
	SyncPausedAt time.Time
	SyncPausedBy string
	// Connected is a mailbox that connected once: something to sign in to
	// it with was stored (a credentials row). One that never did holds
	// nothing, and removing it deletes it for good at once instead of
	// keeping it; its state says nothing of this, since authorizing a
	// mailbox again puts it back to pending_auth.
	Connected bool
	// ServerKind is what the last login recorded found its IMAP server to
	// be (migration 0027): ServerGmail, ServerOther, or empty while none
	// recorded it. A password mailbox's login check records it when the
	// mailbox is added, and every sync login when it changes
	// (SetServerKind). Only a report reads it: the send path asks the
	// server itself at every send.
	ServerKind string
}

// Removed reports whether the mailbox is removed: kept, for a recovery, and
// used by nothing.
func (a Account) Removed() bool { return !a.RemovedAt.IsZero() }

// IMAPAddr is the address to dial.
func (a Account) IMAPAddr() string { return fmt.Sprintf("%s:%d", a.IMAPHost, a.IMAPPort) }

// UsesOAuth reports whether this account authenticates with a bearer token.
func (a Account) UsesOAuth() bool { return a.AuthKind == "oauth2" }

// PasswordRefused reports whether this is a live password mailbox whose mail
// server refuses its password (store.PasswordRefused). Its state stays
// active: the engine goes on trying.
func (a Account) PasswordRefused() bool {
	return !a.Removed() && store.PasswordRefused(a.AuthKind, a.LastError, a.ConsecutiveFailures)
}

// Errors the repository reports.
var (
	// ErrNotFound is an account id nobody knows.
	ErrNotFound = errors.New("account: no such account")
	// ErrDuplicate is an address already linked in the same workspace.
	ErrDuplicate = errors.New("account: that address is already connected")
	// ErrNoCredentials is an account with nothing stored to authenticate with.
	ErrNoCredentials = errors.New("account: no stored credentials")
	// ErrNotPassword is a password for an account that signs in with its
	// provider.
	ErrNotPassword = errors.New("account: the account does not sign in with a password")
	// ErrUnknownOwner is an owner id no user has.
	ErrUnknownOwner = errors.New("account: no such owner")
	// ErrNoWorkspace is a workspace that does not exist, or one the account
	// cannot go into: a linked mailbox in the operator workspace, one nobody
	// linked anywhere else, or a person with no personal workspace.
	ErrNoWorkspace = errors.New("account: no such workspace for this mailbox")
	// ErrNoWorkspaceConsent is a consent to sync of its own recorded for a
	// mailbox that cannot have one at creation: only a team mailbox is
	// linked with its workspace's consent.
	ErrNoWorkspaceConsent = errors.New("account: only a team mailbox is linked with its workspace's consent")
	// ErrOperatorKey is a key pair sent with a mailbox nobody links: an
	// operator mailbox has no key (docs/key-scheme.md section 12.15), since
	// there is no person to hold one.
	ErrOperatorKey = errors.New("account: an operator mailbox has no key")
	// ErrRemovedDuplicate is an address linked again in a workspace that
	// keeps it removed: its address stays taken until it is recovered or
	// deleted for good. Its error is a *RemovedDuplicateError, which says
	// until when.
	ErrRemovedDuplicate = errors.New("account: that address was removed from this workspace and is kept")
	// ErrNotRemoved is recovering, or deleting for good as a removed one, a
	// mailbox that is live.
	ErrNotRemoved = errors.New("account: the mailbox is not removed")
	// ErrRemovalOver is recovering a removed mailbox whose 30 days are
	// over: it is deleted for good at the next sweep, and is no longer
	// recovered.
	ErrRemovalOver = errors.New("account: the removed mailbox's 30 days are over")
	// ErrNoReaderLeft is recovering a team mailbox nobody who could read it
	// is left to read: it would sync for nobody, and read passes only from
	// someone who reads it, so it is deleted for good and linked again.
	ErrNoReaderLeft = errors.New("account: nobody who could read the removed mailbox is left")
)

// RemovedDuplicateError is ErrRemovedDuplicate for one mailbox: the address
// is linked in the workspace as a removed mailbox, kept until PurgeAfter.
type RemovedDuplicateError struct {
	AccountID  string
	PurgeAfter time.Time
}

func (e *RemovedDuplicateError) Error() string {
	return ErrRemovedDuplicate.Error() + " until " + e.PurgeAfter.UTC().Format(time.DateOnly)
}

// Is makes errors.Is(err, ErrRemovedDuplicate) hold.
func (e *RemovedDuplicateError) Is(target error) bool { return target == ErrRemovedDuplicate }

// Repository reads and writes accounts and their sealed credentials.
//
// Every change of an account's state is journaled as account.state in the
// transaction that makes it, and published to the bus once that transaction
// has committed; then whoever registered with OnChange hears about it. That
// is how the sync engine learns an account became usable or stopped being so
// without polling, whichever path changed it: a consent finishing in the
// background, a token source finding its grant dead, a person removing a
// mailbox.
type Repository struct {
	store   *store.Store
	sealer  secrets.Sealer
	now     func() time.Time
	journal *events.Journal

	notifyMu sync.Mutex
	bus      *events.Bus
	onChange []func(accountID string)
	// log says what a listener's panic was (tell); the registry's, which it
	// hands over, or none.
	log *slog.Logger
}

// NewRepository builds the repository. sealer seals and opens the
// credentials, each bound to its account and field.
func NewRepository(s *store.Store, sealer secrets.Sealer) *Repository {
	return &Repository{
		store: s, sealer: sealer, now: s.Now, journal: events.NewJournal(s), log: slog.New(slog.DiscardHandler),
	}
}

// logTo has the repository say on log what it cannot return to anyone.
func (r *Repository) logTo(log *slog.Logger) {
	r.notifyMu.Lock()
	defer r.notifyMu.Unlock()
	r.log = log
}

// PublishTo sends the account.state events the repository journals to bus,
// after each commit. Without a bus they are still journaled — replay reads
// the table, not the bus — only nobody attached hears them live.
func (r *Repository) PublishTo(bus *events.Bus) {
	r.notifyMu.Lock()
	defer r.notifyMu.Unlock()
	r.bus = bus
}

// OnChange registers fn to be told, after the change has committed, the id of
// every account that was created, removed, changed state or had its folder
// overrides changed — anything that can decide whether and how it syncs.
//
// fn runs on whichever goroutine made the change: a request, a consent
// finishing in the background, or a sync worker whose token refresh found
// the grant dead. It must not block and must not call back into the
// repository; hand the id to something that acts on it later.
func (r *Repository) OnChange(fn func(accountID string)) {
	r.notifyMu.Lock()
	defer r.notifyMu.Unlock()
	r.onChange = append(r.onChange, fn)
}

// StateChange is the account.state payload: an account moved from Previous
// to State. It is the store's, which writes it too, for an attempt that ends
// with whoever started it (store.EndAttemptsTx).
type StateChange = store.AccountState

// journalState writes account.state inside tx when from and to differ.
func (r *Repository) journalState(ctx context.Context, tx *sql.Tx, id string, from, to State, reason string, at time.Time) ([]events.Event, error) {
	if from == to {
		return nil, nil
	}
	ev, err := events.New(events.TypeAccountState, id, at, StateChange{
		AccountID: id, State: string(to), Previous: string(from), Reason: reason,
	})
	if err != nil {
		return nil, err
	}
	return r.journal.Append(ctx, tx, []events.Event{ev})
}

// committed publishes what a committed transaction journaled and tells every
// OnChange listener about the accounts it touched. It always returns: what
// the transaction did is done, and whoever asked for it is told so whatever a
// listener makes of the news (tell).
func (r *Repository) committed(evs []events.Event, ids ...string) {
	r.notifyMu.Lock()
	bus := r.bus
	listeners := append([]func(string){}, r.onChange...)
	log := r.log
	r.notifyMu.Unlock()
	if bus != nil && len(evs) > 0 {
		bus.Publish(evs...)
	}
	for _, id := range ids {
		for _, fn := range listeners {
			tell(log, fn, id)
		}
	}
}

// tell tells one OnChange listener about an account. A panic of the
// listener's is recovered and logged, and the listeners after it are still
// told: let go on, it would answer a change that was committed as one that
// failed, and a person would make it again. What it panicked with is only
// named by its type, since nobody checked what it may quote.
func tell(log *slog.Logger, fn func(accountID string), id string) {
	defer func() {
		if p := recover(); p != nil {
			log.Error("a listener for changed accounts panicked; the change stands",
				"account", id, "panic_type", fmt.Sprintf("%T", p), "stack", string(debug.Stack()))
		}
	}()
	fn(id)
}

// currentStateTx reads an account's state inside tx.
func currentStateTx(ctx context.Context, tx *sql.Tx, id string) (State, error) {
	var state string
	err := tx.QueryRowContext(ctx, `SELECT state FROM accounts WHERE id = ?`, id).Scan(&state)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("account: read state: %w", err)
	}
	return State(state), nil
}

// liveStateTx is currentStateTx for a live account: a removed one is
// ErrNotFound.
func liveStateTx(ctx context.Context, tx *sql.Tx, id string) (State, error) {
	var state string
	err := tx.QueryRowContext(ctx, `SELECT state FROM accounts WHERE id = ? AND removed_at = 0`, id).Scan(&state)
	if errors.Is(err, sql.ErrNoRows) {
		return "", ErrNotFound
	}
	if err != nil {
		return "", fmt.Errorf("account: read state: %w", err)
	}
	return State(state), nil
}

// WithClock overrides the clock, for tests.
func (r *Repository) WithClock(now func() time.Time) *Repository {
	r.now = now
	return r
}

const accountColumns = `id, workspace_id, email, display_name, provider, auth_kind, imap_host, imap_port,
	smtp_host, smtp_port, smtp_tls, login_user, oauth_tenant, coalesce(owner_user_id, ''), oauth_client,
	sync_tier, sync_tier_resolved, save_sent_copy, initial_days, folder_overrides, state, state_reason,
	last_ok_at, last_error, consecutive_failures, next_retry_at, created_at, updated_at,
	linked_by, sync_enabled_at, sync_enabled_by, sync_consent_version, sync_enabled_via = 'migration',
	removed_at, removed_by, purge_after, sync_held_at, sync_paused_at, sync_paused_by,
	EXISTS (SELECT 1 FROM credentials c WHERE c.account_id = accounts.id), server_kind`

// OAuth clients an account's grant can come from.
const (
	ClientInstalled = "installed"
	ClientWeb       = "web"
)

// Visibility is which accounts a caller may know exist. Built by
// internal/service from the caller, and turned into SQL here, so listing and
// fetching one account apply the rule the same way.
//
// A person sees a mailbox as an active member of its workspace, active on
// the instance, who holds a grant on it or, as an owner or an admin of the
// workspace, manages it by their role. Need narrows to the mailboxes on which
// they may do what it names: read, act and send come only from a grant, never
// from a role; manage from either. Read is the one rule's (store.ReaderSQL):
// on a mailbox that has a key, the flag and a grant at its current epoch, so
// a member waiting for the key sees the card and reads nothing; act needs it
// too, since an action names messages its actor reads. A workspace key sees
// a mailbox it holds something on, and Need narrows to what it holds; a key
// never manages. Whether the key still works is its authentication's, and
// the re-check's before every answer, as a session's is. A closed team's
// mailboxes reach neither a person nor a key (store.OpenWorkspaceSQL),
// whatever they hold there; the operator's own views (All, Unowned) are not
// narrowed by it.
//
// A removed mailbox (migration 0020) is seen by nobody, the daemon's own
// reads (All) included: it is kept for a recovery and used by nothing
// meanwhile. Only what asks for a removed mailbox by name — listing,
// recovering and deleting the removed ones — reads it.
type Visibility struct {
	// All is every account, for the daemon's own reads.
	All bool
	// UserID sees the mailboxes of their workspaces they hold a grant on or
	// manage by their role.
	UserID string
	// Key sees the mailboxes a workspace key, by its prefix, holds something
	// on (key_access).
	Key string
	// Unowned also sees the operator workspace's mailboxes: what an instance
	// key reaches.
	Unowned bool
	// Need is what the caller must be able to do with the mailbox; the zero
	// value is seeing its card. It narrows a person's and a key's halves of
	// the rule, not the operator workspace's.
	Need workspace.Flags
	// Workspace narrows to one workspace's mailboxes; empty is every one.
	Workspace string
	// NoTeams leaves every team's mailboxes out, whatever else would show
	// them: an edition that does not offer team workspaces.
	NoTeams bool
}

// clause is the WHERE fragment for v, over the accounts table, with its
// arguments. A Visibility naming nobody sees nothing, and none sees a
// removed mailbox.
func (v Visibility) clause() (string, []any) {
	where, args := "accounts.removed_at = 0", []any(nil)
	if !v.All {
		var parts []string
		if v.UserID != "" {
			byRole := !v.Need.Read && !v.Need.Act && !v.Need.Send
			parts = append(parts, `EXISTS (SELECT 1 FROM workspace_members m JOIN users u ON u.id = m.user_id
		           WHERE m.workspace_id = accounts.workspace_id AND m.user_id = ? AND m.status = 'active'
		             AND u.status = 'active' AND `+store.OpenWorkspaceSQL("accounts.workspace_id")+`
		             AND (EXISTS (SELECT 1 FROM mailbox_access g WHERE g.account_id = accounts.id AND g.user_id = m.user_id
		                            AND g.read >= ? AND g.act >= ? AND g.send >= ?
		                            AND (NOT ? OR `+store.ReaderSQL("g")+`)
		                            AND (g.manage >= ? OR m.role IN ('owner', 'admin')))
		                  OR (? AND m.role IN ('owner', 'admin'))))`)
			args = append(args, v.UserID, v.Need.Read, v.Need.Act, v.Need.Send, v.Need.Read || v.Need.Act, v.Need.Manage, byRole)
		}
		if v.Key != "" {
			parts = append(parts, `(EXISTS (SELECT 1 FROM key_access x
		           WHERE x.key_prefix = ? AND x.account_id = accounts.id
		             AND x.read >= ? AND x.act >= ? AND x.send >= ? AND NOT ?)
		         AND `+store.OpenWorkspaceSQL("accounts.workspace_id")+`)`)
			args = append(args, v.Key, v.Need.Read, v.Need.Act, v.Need.Send, v.Need.Manage)
		}
		if v.Unowned {
			parts = append(parts, `accounts.workspace_id = '`+workspace.OperatorID+`'`)
		}
		who := "0"
		if len(parts) > 0 {
			who = "(" + strings.Join(parts, " OR ") + ")"
		}
		where += " AND " + who
	}
	if v.NoTeams {
		where += ` AND NOT EXISTS (SELECT 1 FROM workspaces tw
		                           WHERE tw.id = accounts.workspace_id AND tw.kind = 'team')`
	}
	if v.Workspace != "" {
		where += ` AND accounts.workspace_id = ?`
		args = append(args, v.Workspace)
	}
	return where, args
}

// Create registers an account. It starts in pending_auth: nothing syncs until
// a credential has been stored for it.
//
// linker is the person who links it, who gets read, act and send on it in
// the same transaction, which also checks they are an active member of its
// workspace; empty for the operator. The mailbox goes into a.WorkspaceID, or
// else the linker's personal workspace, or the operator workspace when nobody
// links it. It names its person (OwnerUserID) exactly when that workspace is
// personal. An address that workspace already holds, live or removed, is
// refused in the same transaction, a Gmail account's under every spelling
// (duplicateOfTx).
func (r *Repository) Create(ctx context.Context, a Account, linker string) (Account, error) {
	return r.create(ctx, a, linker, nil, nil, nil, nil)
}

// createWithPassword is Create for a password account whose login has been
// proved: the password is sealed first, and the account, its password and
// its move to active are then one transaction. A sealer that cannot seal (a
// key service not reached, throttled or refusing the call) leaves nothing
// behind, and the same add can be tried again; a write that fails leaves no
// account without its password, which no route could give it afterwards.
func (r *Repository) createWithPassword(ctx context.Context, a Account, linker string, key *workspace.LinkKey,
	also func(context.Context, *sql.Tx) error, password string, beside Beside,
) (Account, error) {
	// Sealed outside the transaction: a call to a key service must not hold
	// the database's one writer. The id is the account's before it exists.
	sealed, err := r.sealer.Seal(ctx, secrets.Credential(a.ID, "password"), []byte(password))
	if err != nil {
		return Account{}, fmt.Errorf("account: seal password: %w", err)
	}
	a.State = StatePendingAuth
	return r.create(ctx, a, linker, key, also, func(tx *sql.Tx, at time.Time) ([]events.Event, error) {
		if err := r.putCredential(ctx, tx, a.ID, "password", sealed, at.Unix()); err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE accounts SET state = ?, state_reason = '', state_changed_at = ?, updated_at = ?
			  WHERE id = ?`, string(StateActive), at.Unix(), at.Unix(), a.ID); err != nil {
			return nil, fmt.Errorf("account: set state: %w", err)
		}
		return r.journalState(ctx, tx, a.ID, StatePendingAuth, StateActive, "", at)
	}, beside)
}

// create is Create with a check run first in its transaction, under ctx,
// the write's own context, and then after the account's insert, both in that
// transaction; nil runs nothing.
// then stores the account's first credential, so the account returned has
// connected, in the state then left it in; what then journals is published
// after the commit.
//
// key, when not nil, is the mailbox's first key pair and its linker's grant,
// which the browser that links it made (docs/key-scheme.md sections 8 and
// 12.11): written after the insert and the linker's flags, before then, in
// the same transaction (workspace.WriteLinkKeyTx). Only with a linker: a
// mailbox nobody links is the operator's, which has no key (ErrOperatorKey).
//
// beside, when not nil, makes what is kept beside the mailbox, written last of
// all in that transaction (Beside).
func (r *Repository) create(ctx context.Context, a Account, linker string, key *workspace.LinkKey,
	also func(context.Context, *sql.Tx) error, then func(tx *sql.Tx, at time.Time) ([]events.Event, error),
	beside Beside,
) (Account, error) {
	if key != nil && linker == "" {
		return Account{}, ErrOperatorKey
	}
	now := r.now().UTC().Truncate(time.Second)
	a.CreatedAt, a.UpdatedAt = now, now
	if a.State == "" {
		a.State = StatePendingAuth
	}
	if a.InitialDays == 0 {
		a.InitialDays = PersonInitialDays
	}
	if a.FolderOverrides == nil {
		a.FolderOverrides = map[string]string{}
	}
	if a.OAuthClient == "" {
		a.OAuthClient = ClientInstalled
	}
	if a.LinkedBy == "" {
		a.LinkedBy = linker
	}
	overrides, err := json.Marshal(a.FolderOverrides)
	if err != nil {
		return Account{}, fmt.Errorf("account: encode folder overrides: %w", err)
	}

	var evs []events.Event
	err = r.store.Write(ctx, func(tx *sql.Tx) error {
		if also != nil {
			if err := also(ctx, tx); err != nil {
				return err
			}
		}
		w, err := workspaceForTx(ctx, tx, a.WorkspaceID, linker)
		if err != nil {
			return err
		}
		a.WorkspaceID, a.OwnerUserID = w.ID, w.PersonID
		consent := a.SyncConsent
		switch {
		case consent.At == 0:
			consent = store.MailboxConsent{}
		case w.Kind != workspace.KindTeam || consent.Migrated:
			return ErrNoWorkspaceConsent
		default:
			// Given in this transaction, whatever the caller's clock said.
			consent.At = now.Unix()
		}
		a.SyncConsent = consent
		// The writer is serialized: no other insert can come between this
		// read and the one below.
		if err := duplicateOfTx(ctx, tx, a.WorkspaceID, a.Provider, a.Email); err != nil {
			return err
		}
		_, err = tx.ExecContext(ctx,
			`INSERT INTO accounts(id, workspace_id, email, display_name, provider, auth_kind, imap_host, imap_port,
			 smtp_host, smtp_port, smtp_tls, login_user, oauth_tenant, owner_user_id, oauth_client,
			 sync_tier, save_sent_copy, initial_days, folder_overrides, state, state_reason,
			 state_changed_at, created_at, updated_at, linked_by, sync_enabled_at, sync_enabled_by, sync_consent_version,
			 server_kind)
			 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, '', ?, ?, ?, ?, ?, ?, ?, ?)`,
			a.ID, a.WorkspaceID, a.Email, a.DisplayName, string(a.Provider), a.AuthKind, a.IMAPHost, a.IMAPPort,
			a.SMTPHost, a.SMTPPort, a.SMTPTLS, a.LoginUser, a.Tenant, nullable(a.OwnerUserID), a.OAuthClient,
			orDefault(a.SyncTier, "auto"), boolToInt(a.SaveSentCopy), a.InitialDays, string(overrides),
			string(a.State), now.Unix(), now.Unix(), now.Unix(), a.LinkedBy, consent.At, consent.By, consent.Version,
			a.ServerKind)
		if store.IsUnique(err) {
			return duplicateTx(ctx, tx, a.WorkspaceID, a.Email)
		}
		if store.IsForeignKey(err) {
			return ErrUnknownOwner
		}
		if err != nil {
			return fmt.Errorf("account: insert: %w", err)
		}
		if linker != "" {
			if err := workspace.GrantLinkTx(ctx, tx, a.ID, a.WorkspaceID, linker, now); err != nil {
				return err
			}
		}
		if key != nil {
			if err := workspace.WriteLinkKeyTx(ctx, tx, a.ID, linker, *key, now); err != nil {
				return err
			}
		}
		if then != nil {
			if evs, err = then(tx, now); err != nil {
				return err
			}
			if a.State, err = currentStateTx(ctx, tx, a.ID); err != nil {
				return err
			}
			a.Connected = true
		}
		if beside == nil {
			return nil
		}
		puts, err := beside(Added{AccountID: a.ID, WorkspaceID: a.WorkspaceID, At: now})
		if err != nil {
			return fmt.Errorf("account: make what is kept beside the mailbox: %w", err)
		}
		return store.WriteExtensionPutsTx(ctx, tx, puts, now.Unix())
	})
	if err != nil {
		return Account{}, err
	}
	r.committed(evs, a.ID)
	return a, nil
}

// workspaceForTx is the workspace a new account goes into, checked: the one
// it names, or else its linker's personal workspace, or the operator's for a
// mailbox nobody links. A mailbox somebody links never goes into the operator
// workspace, and one nobody links never anywhere else.
func workspaceForTx(ctx context.Context, tx *sql.Tx, workspaceID, linker string) (workspace.Workspace, error) {
	switch {
	case workspaceID == "" && linker == "":
		return workspace.GetTx(ctx, tx, workspace.OperatorID)
	case workspaceID == "":
		w, err := workspace.PersonalOfTx(ctx, tx, linker)
		if errors.Is(err, workspace.ErrNotFound) {
			return workspace.Workspace{}, fmt.Errorf("%w: the person has no personal workspace", ErrNoWorkspace)
		}
		return w, err
	}
	w, err := workspace.GetTx(ctx, tx, workspaceID)
	if errors.Is(err, workspace.ErrNotFound) {
		return workspace.Workspace{}, ErrNoWorkspace
	}
	if err != nil {
		return workspace.Workspace{}, err
	}
	if (w.Kind == workspace.KindOperator) != (linker == "") {
		return workspace.Workspace{}, ErrNoWorkspace
	}
	return w, nil
}

// Get reads one live account: a removed one is ErrNotFound. It is what
// every use of a mailbox reads it through — the sync engine, the registry's
// mailbox (every IMAP and SMTP connection and every token refresh), a
// consent attempt, a question about its access — so a removed mailbox is
// none of them.
func (r *Repository) Get(ctx context.Context, id string) (Account, error) {
	row := r.store.Reader().QueryRowContext(ctx,
		`SELECT `+accountColumns+` FROM accounts WHERE id = ? AND removed_at = 0`, id)
	a, err := scanAccount(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Account{}, ErrNotFound
	}
	return a, err
}

// GetByEmail reads the account linked under an address in one workspace,
// a removed one included: its address stays taken while it is kept. The
// same address may be linked in several workspaces, each its own mailbox;
// within one it is linked at most once.
func (r *Repository) GetByEmail(ctx context.Context, workspaceID, email string) (Account, error) {
	row := r.store.Reader().QueryRowContext(ctx,
		`SELECT `+accountColumns+` FROM accounts WHERE workspace_id = ? AND email = ? COLLATE NOCASE`,
		workspaceID, email)
	a, err := scanAccount(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Account{}, ErrNotFound
	}
	return a, err
}

// WorkspaceFor is the workspace Create would put a mailbox into, without
// creating anything: for a check made before a slow step, which create
// repeats in its own transaction.
func (r *Repository) WorkspaceFor(ctx context.Context, workspaceID, linker string) (string, error) {
	// A read-only transaction on the reader pool: nothing here writes.
	tx, err := r.store.Reader().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return "", fmt.Errorf("account: begin: %w", err)
	}
	//nolint:errcheck // a read-only transaction; nothing to keep or lose
	defer func() { _ = tx.Rollback() }()
	w, err := workspaceForTx(ctx, tx, workspaceID, linker)
	if err != nil {
		return "", err
	}
	return w.ID, nil
}

// GetVisible reads one account if v may see it, and reports ErrNotFound
// otherwise: an account somebody else owns does not exist, as far as the
// caller can tell.
func (r *Repository) GetVisible(ctx context.Context, id string, v Visibility) (Account, error) {
	where, args := v.clause()
	row := r.store.Reader().QueryRowContext(ctx,
		`SELECT `+accountColumns+` FROM accounts WHERE id = ? AND `+where, append([]any{id}, args...)...)
	a, err := scanAccount(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Account{}, ErrNotFound
	}
	return a, err
}

// List returns every account, oldest first.
func (r *Repository) List(ctx context.Context) ([]Account, error) {
	return r.ListVisible(ctx, Visibility{All: true})
}

// OwnedBy returns the mailboxes of a person's personal workspace, oldest
// first, whether or not they are still active, removed ones included: the
// mailboxes that sync under their own consent, and go with them.
func (r *Repository) OwnedBy(ctx context.Context, userID string) ([]Account, error) {
	rows, err := r.store.Reader().QueryContext(ctx,
		`SELECT `+accountColumns+` FROM accounts WHERE owner_user_id = ? ORDER BY created_at, id`, userID)
	if err != nil {
		return nil, fmt.Errorf("account: list owned: %w", err)
	}
	//nolint:errcheck // read-only query
	defer func() { _ = rows.Close() }()
	var out []Account
	for rows.Next() {
		a, err := scanAccount(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("account: list owned: %w", err)
	}
	return out, nil
}

// ListVisible returns the accounts v may see, oldest first. The filter runs in
// SQL rather than over every row in Go, so a member's listing never holds
// other people's accounts even briefly.
func (r *Repository) ListVisible(ctx context.Context, v Visibility) ([]Account, error) {
	return listVisible(ctx, r.store.Reader(), v)
}

// queryer is what a read runs on: the reader pool, or a read transaction.
type queryer interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// listVisible is ListVisible on q.
func listVisible(ctx context.Context, q queryer, v Visibility) ([]Account, error) {
	where, args := v.clause()
	rows, err := q.QueryContext(ctx,
		`SELECT `+accountColumns+` FROM accounts WHERE `+where+` ORDER BY created_at, id`, args...)
	if err != nil {
		return nil, fmt.Errorf("account: list: %w", err)
	}
	//nolint:errcheck // read-only query
	defer func() { _ = rows.Close() }()

	var out []Account
	for rows.Next() {
		a, err := scanAccount(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("account: list: %w", err)
	}
	return out, nil
}

// Delete deletes an account for good, at once, live or removed, with
// everything that hangs off it, as an abandoned link that never connected
// goes: with its entries in the mailbox journal in a local workspace, and
// journaled, with no actor, in a workspace from another source. Removing a
// mailbox that did connect keeps it instead (Registry.Remove).
func (r *Repository) Delete(ctx context.Context, id string) error {
	err := r.store.Write(ctx, func(tx *sql.Tx) error {
		var followed bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM accounts a JOIN workspaces w ON w.id = a.workspace_id
			WHERE a.id = ? AND w.source <> 'local')`, id).Scan(&followed); err != nil {
			return fmt.Errorf("account: read the mailbox's workspace: %w", err)
		}
		n, err := purgeTx(ctx, tx, []string{id}, purge{forget: !followed, at: r.now()})
		if err != nil {
			return err
		}
		if n == 0 {
			return ErrNotFound
		}
		return nil
	})
	if err != nil {
		return err
	}
	r.committed(nil, id)
	return nil
}

// deleteOwner deletes for good, in one transaction, the mailboxes that go
// with a person — their personal workspace's, and those of every local team
// whose only member they are (ownedTx), removed ones included, with their
// entries in the mailbox journal — as Delete deletes one, and every consent
// attempt they started anywhere, and then runs also, where the caller deletes
// the person.
// It returns the accounts removed and the attempts dropped, which the
// registry then stops waiting on.
func (r *Repository) deleteOwner(ctx context.Context, userID string, before, also func(*sql.Tx) error, revoke bool,
) ([]string, []store.Attempt, []grantToRevoke, error) {
	var (
		owned  []string
		ended  store.EndedAttempts
		grants []grantToRevoke
	)
	err := r.store.Write(ctx, func(tx *sql.Tx) error {
		if before != nil {
			if err := before(tx); err != nil {
				return err
			}
		}
		var err error
		if owned, err = ownedTx(ctx, tx, userID); err != nil {
			return err
		}
		// They may have started consent on a mailbox that stays, a team's;
		// the attempt is theirs, the mailbox is not. What it says of the
		// mailboxes that go is deleted with them, below.
		if ended, err = endFlowsByTx(ctx, tx, userID, r.now()); err != nil {
			return err
		}
		if revoke {
			if grants, err = r.grantsToRevokeTx(ctx, tx, owned); err != nil {
				return err
			}
		}
		if _, err := purgeTx(ctx, tx, owned, purge{forget: true, at: r.now()}); err != nil {
			return err
		}
		return also(tx)
	})
	if err != nil {
		forgetGrants(grants)
		return nil, nil, nil, err
	}
	r.committed(ended.Events, slices.Concat(owned, ended.Mailboxes)...)
	return owned, ended.Dropped, grants, nil
}

// deleteFlowsBy ends every consent attempt a person started and returns
// them, and every link at the provider they started.
func (r *Repository) deleteFlowsBy(ctx context.Context, userID string) ([]store.Attempt, error) {
	var ended store.EndedAttempts
	err := r.store.Write(ctx, func(tx *sql.Tx) error {
		var err error
		ended, err = endFlowsByTx(ctx, tx, userID, r.now())
		return err
	})
	if err != nil {
		return nil, err
	}
	r.committed(ended.Events, ended.Mailboxes...)
	return ended.Dropped, nil
}

// ownedTx lists the mailboxes that go with a person: the ones of their
// personal workspace, and those of every team that goes with them, by the
// rule the deletion of its workspace follows (workspace.GoesWithPersonSQL: a
// local team whose only member they are). A team from another source keeps
// its mailboxes whoever leaves it.
func ownedTx(ctx context.Context, tx *sql.Tx, userID string) ([]string, error) {
	//nolint:gosec // G202: built from constants alone (GoesWithPersonSQL's fragment); nothing is interpolated
	rows, err := tx.QueryContext(ctx, `SELECT id FROM accounts WHERE owner_user_id = ?1
		UNION
		SELECT a.id FROM accounts a JOIN workspaces w ON w.id = a.workspace_id
		 WHERE `+workspace.GoesWithPersonSQL("w", "?1")+`
		ORDER BY 1`, userID)
	if err != nil {
		return nil, fmt.Errorf("account: list owned: %w", err)
	}
	//nolint:errcheck // read to the end below; a close failure changes nothing
	defer func() { _ = rows.Close() }()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("account: list owned: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("account: list owned: %w", err)
	}
	return ids, nil
}

// endFlowsByTx ends, inside the caller's transaction, every consent attempt a
// person started, what the mailboxes that waited for one say included
// (store.EndAttemptsTx), and every link at the provider they started
// (store.EndLinksTx), which nothing waits on here.
func endFlowsByTx(ctx context.Context, tx *sql.Tx, userID string, at time.Time) (store.EndedAttempts, error) {
	if err := store.EndLinksTx(ctx, tx, store.LinksOf{StartedBy: userID}); err != nil {
		return store.EndedAttempts{}, err
	}
	return store.EndAttemptsTx(ctx, tx, store.AttemptsOf{StartedBy: userID}, at)
}

// purge says what a deletion for good does to the mailbox journal
// (store.JournalMailboxTx).
type purge struct {
	// forget deletes the mailboxes' entries in the journal with them: a
	// person closed, a link that never connected abandoned in a local
	// workspace. Otherwise the entries stay, their names forgotten, and the
	// deletion is journaled.
	forget bool
	// actor is who deleted them for good, journaled: "usr_…",
	// "key:<prefix>", "cli" or store.ActorSweep.
	actor string
	// at is when.
	at time.Time
}

// purgeTx deletes accounts for good, and everything that refers to them,
// inside the caller's transaction, and reports how many accounts it deleted.
// It reads no removal and no team's state: a removed mailbox, one of a
// closed team included, goes as a live one does.
//
// Most of it is the schema's ON DELETE CASCADE: credentials, pending consent,
// folders, messages with their parts, bodies and full-text rows, drafts, sends,
// key restrictions and what keys hold on them (a workspace key left with no
// mailbox reaches nothing; a carried-over one is revoked by the schema's
// trigger). Five things are not, and go here first:
//
//   - A live instance key restricted to nothing but these accounts is
//     revoked, saying its last mailbox went (restriction_emptied). Its
//     restriction rows cascade away, and an instance key with no restriction
//     rows reaches every operator mailbox: without this, deleting the one
//     mailbox a key was limited to would hand it all of them.
//   - The event journal names accounts without a foreign key, so that event
//     retention cannot cascade into pending webhook deliveries. The accounts'
//     events, and any delivery of them, are deleted explicitly.
//   - A webhook's accounts are a JSON list. These ids come out of it, and a
//     hook left with none — which would read as every account — is deleted.
//   - The mailbox journal names them without a foreign key too, so that it
//     outlives them: their entries forget the mailboxes' names, and the
//     deletion is journaled; or, as p says, the entries go with them. A
//     pause's notices are withdrawn first (store.EndPauseTx), in a
//     workspace from another source whose journal stays.
//   - A failed link at the provider names the address it was refused for,
//     and goes with the mailbox under that address, in any of its spellings
//     (forgetFailedLinksTx); a connected one names the mailbox by its id
//     alone, which the schema sets to NULL.
func purgeTx(ctx context.Context, tx *sql.Tx, ids []string, p purge) (int, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	if err := store.EndPauseTx(ctx, tx, ids, p.at.Unix()); err != nil {
		return 0, err
	}
	if p.forget {
		if err := store.DeleteMailboxEventsTx(ctx, tx, ids); err != nil {
			return 0, err
		}
	} else {
		if err := store.ForgetMailboxNamesTx(ctx, tx, ids); err != nil {
			return 0, err
		}
		for _, id := range ids {
			_, _, err := store.JournalMailboxTx(ctx, tx, store.MailboxEvent{
				Kind: store.MailboxPurged, AccountID: id, Actor: p.actor, At: p.at.Unix(),
			}, nil, false)
			switch {
			case errors.Is(err, store.ErrNoSuchMailbox):
				// Not there: nothing to journal, and nothing below deletes it.
			case err != nil:
				return 0, err
			}
		}
	}
	if err := revokeKeysLimitedToTx(ctx, tx, ids, p.at.Unix()); err != nil {
		return 0, err
	}
	list, err := json.Marshal(ids)
	if err != nil {
		return 0, fmt.Errorf("account: encode ids: %w", err)
	}
	if err := forgetFailedLinksTx(ctx, tx, string(list)); err != nil {
		return 0, err
	}
	now := p.at.Unix()
	const in = `(SELECT value FROM json_each(?))`
	steps := []struct {
		what  string
		query string
		args  []any
	}{
		{"delete deliveries of their events", `DELETE FROM webhook_deliveries
		   WHERE event_seq IN (SELECT seq FROM events WHERE account_id IN ` + in + `)`,
			[]any{list}},
		{"delete their events", `DELETE FROM events WHERE account_id IN ` + in, []any{list}},
		{"delete the webhooks limited to them", `DELETE FROM webhooks
		   WHERE json_array_length(accounts_json) > 0
		     AND NOT EXISTS (SELECT 1 FROM json_each(webhooks.accounts_json) a WHERE a.value NOT IN ` + in + `)`,
			[]any{list}},
		{"take them out of other webhooks", `UPDATE webhooks
		     SET accounts_json = (SELECT json_group_array(a.value) FROM json_each(webhooks.accounts_json) a
		                           WHERE a.value NOT IN ` + in + `),
		         updated_at = ?
		   WHERE EXISTS (SELECT 1 FROM json_each(webhooks.accounts_json) a WHERE a.value IN ` + in + `)`,
			[]any{list, now, list}},
	}
	for _, step := range steps {
		if _, err := tx.ExecContext(ctx, step.query, step.args...); err != nil {
			return 0, fmt.Errorf("account: delete: %s: %w", step.what, err)
		}
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM accounts WHERE id IN `+in, list)
	if err != nil {
		return 0, fmt.Errorf("account: delete: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("account: delete: %w", err)
	}
	return int(n), nil
}

// revokeKeysLimitedToTx revokes, inside the caller's transaction, every live
// instance key restricted to nothing but these accounts, saying its last
// mailbox went (restriction_emptied): what goes before their restriction
// rows do, whether the accounts are deleted for good or removed. An instance
// key with no restriction rows reaches every operator mailbox, so a key left
// with none must already be revoked.
func revokeKeysLimitedToTx(ctx context.Context, tx *sql.Tx, ids []string, now int64) error {
	list, err := json.Marshal(ids)
	if err != nil {
		return fmt.Errorf("account: encode ids: %w", err)
	}
	const in = `(SELECT value FROM json_each(?))`
	if _, err := tx.ExecContext(ctx, `UPDATE api_keys SET revoked_at = ?, stop_reason = ?
		   WHERE revoked_at = 0
		     AND EXISTS (SELECT 1 FROM api_key_accounts r
		                  WHERE r.key_prefix = api_keys.prefix AND r.account_id IN `+in+`)
		     AND NOT EXISTS (SELECT 1 FROM api_key_accounts r
		                      WHERE r.key_prefix = api_keys.prefix AND r.account_id NOT IN `+in+`)`,
		now, string(workspace.KeyStopRestrictionEmptied), string(list), string(list)); err != nil {
		return fmt.Errorf("account: revoke the keys limited to them: %w", err)
	}
	return nil
}

// duplicateTx is the error of an address already linked in a workspace,
// inside the caller's transaction: ErrDuplicate, or, for a removed mailbox
// that keeps it taken, a *RemovedDuplicateError.
func duplicateTx(ctx context.Context, tx *sql.Tx, workspaceID, email string) error {
	var (
		id         string
		purgeAfter int64
	)
	err := tx.QueryRowContext(ctx, `SELECT id, purge_after FROM accounts
		WHERE workspace_id = ? AND email = ? COLLATE NOCASE AND removed_at <> 0`, workspaceID, email).Scan(&id, &purgeAfter)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return ErrDuplicate
	case err != nil:
		return fmt.Errorf("account: read the address's mailbox: %w", err)
	}
	return &RemovedDuplicateError{AccountID: id, PurgeAfter: unixOrZero(purgeAfter)}
}

// duplicateOf is duplicateOfTx read before anything slow, in a read-only
// transaction: create asks again in its own, which is the answer that counts.
func (r *Repository) duplicateOf(ctx context.Context, workspaceID string, kind provider.Kind, email string) error {
	tx, err := r.store.Reader().BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return fmt.Errorf("account: begin: %w", err)
	}
	//nolint:errcheck // a read-only transaction; nothing to keep or lose
	defer func() { _ = tx.Rollback() }()
	return duplicateOfTx(ctx, tx, workspaceID, kind, email)
}

// duplicateOfTx is the error of linking email, for a mailbox of kind, into a
// workspace that already holds it, inside the caller's transaction, or nil.
// An address is linked once per workspace without regard to case, and a
// Gmail mailbox once under every spelling of its account (canonicalAddress),
// live or removed: ErrDuplicate, or, for a removed mailbox that keeps it
// taken, a *RemovedDuplicateError. A live mailbox answers before a removed
// one, which recovering or deleting would not free the address from.
func duplicateOfTx(ctx context.Context, tx *sql.Tx, workspaceID string, kind provider.Kind, email string) error {
	rows, err := tx.QueryContext(ctx, `SELECT id, email, provider, removed_at, purge_after FROM accounts
		 WHERE workspace_id = ?1 AND (email = ?2 COLLATE NOCASE OR (?3 = ?4 AND provider = ?4))
		 ORDER BY removed_at <> 0, id`, workspaceID, email, string(kind), string(provider.KindGmail))
	if err != nil {
		return fmt.Errorf("account: read the workspace's addresses: %w", err)
	}
	//nolint:errcheck // read-only query
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var (
			id, other, otherKind  string
			removedAt, purgeAfter int64
		)
		if err := rows.Scan(&id, &other, &otherKind, &removedAt, &purgeAfter); err != nil {
			return fmt.Errorf("account: read the workspace's addresses: %w", err)
		}
		switch {
		case !sameMailbox(kind, email, provider.Kind(otherKind), other):
			continue
		case removedAt == 0:
			return ErrDuplicate
		}
		return &RemovedDuplicateError{AccountID: id, PurgeAfter: unixOrZero(purgeAfter)}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("account: read the workspace's addresses: %w", err)
	}
	return nil
}

// SetState records where an account stands and why.
//
// A change of state is journaled as account.state in the same transaction.
func (r *Repository) SetState(ctx context.Context, id string, state State, reason string) error {
	at := r.now()
	now := at.Unix()
	var evs []events.Event
	err := r.store.Write(ctx, func(tx *sql.Tx) error {
		previous, err := currentStateTx(ctx, tx, id)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE accounts SET state = ?, state_reason = ?, state_changed_at = ?, updated_at = ?
			  WHERE id = ?`, string(state), reason, now, now, id); err != nil {
			return fmt.Errorf("account: set state: %w", err)
		}
		evs, err = r.journalState(ctx, tx, id, previous, state, reason, at)
		return err
	})
	if err != nil {
		return err
	}
	if len(evs) > 0 {
		r.committed(evs, id)
	}
	return nil
}

// Rename sets a live mailbox's name, once check, run first in the same
// transaction, allows it: ErrNotFound for no mailbox, a removed one included.
// Only the name changes, so nothing is journaled and no listener is told: a
// name decides nothing about sync. A mailbox that holds the name already is
// not written. The row is answered as it is now.
func (r *Repository) Rename(ctx context.Context, id, name string, check func(*sql.Tx) error) (Account, error) {
	out, _, err := r.RenameFor(ctx, nil, id, name, check)
	return out, err
}

// RenameFor is Rename as a request an extension carries for a person decides
// it (store.Request): recorded in the rename's transaction, as having changed
// nothing when the mailbox holds that name already. It reports whether the
// name changed. A nil request is Rename.
func (r *Repository) RenameFor(ctx context.Context, req *store.Request, id, name string, check func(*sql.Tx) error) (Account, bool, error) {
	var (
		out     Account
		changed bool
	)
	err := r.store.WriteRequest(ctx, req, id, func(tx *sql.Tx) error {
		if check != nil {
			if err := check(tx); err != nil {
				return err
			}
		}
		var current string
		err := tx.QueryRowContext(ctx, `SELECT display_name FROM accounts WHERE id = ? AND removed_at = 0`, id).Scan(&current)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return ErrNotFound
		case err != nil:
			return fmt.Errorf("account: rename: %w", err)
		}
		if current != name {
			if _, err := tx.ExecContext(ctx, `UPDATE accounts SET display_name = ?, updated_at = ? WHERE id = ? AND removed_at = 0`,
				name, r.now().Unix(), id); err != nil {
				return fmt.Errorf("account: rename: %w", err)
			}
			changed = true
		}
		out, err = scanAccount(tx.QueryRowContext(ctx, `SELECT `+accountColumns+` FROM accounts WHERE id = ?`, id))
		return err
	}, func() store.RequestOutcome { return store.RequestOutcome{Changed: changed} })
	if err != nil {
		return Account{}, false, err
	}
	return out, changed, nil
}

// MarkNeedsReauth stops an account until a person consents again.
func (r *Repository) MarkNeedsReauth(ctx context.Context, id, reason string) error {
	return r.SetState(ctx, id, StateNeedsReauth, reason)
}

// SetResolvedTier records which synchronisation path the server's capabilities
// chose, so an operator can see it without reading logs.
func (r *Repository) SetResolvedTier(ctx context.Context, id, tier string) error {
	now := r.now().Unix()
	return r.store.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`UPDATE accounts SET sync_tier_resolved = ?, updated_at = ? WHERE id = ?`, tier, now, id)
		if err != nil {
			return fmt.Errorf("account: set resolved tier: %w", err)
		}
		return nil
	})
}

// What a login found a mailbox's IMAP server to be (Account.ServerKind).
const (
	// ServerGmail is Gmail's server, whatever the mailbox calls it: one of
	// Google's IMAP hosts, or one that advertised Gmail's extension
	// (provider.IsGmailServer). Gmail files the copy of what is sent itself.
	ServerGmail = "gmail"
	// ServerOther is any other server.
	ServerOther = "other"
)

// ServerKindOf is what a server is, from what it advertised after login and
// the host the mailbox dials: the send path's own test
// (provider.IsGmailServer).
func ServerKindOf(caps provider.Caps, host string) string {
	if provider.IsGmailServer(caps, host) {
		return ServerGmail
	}
	return ServerOther
}

// SetServerKind records what a login found a mailbox's server to be, and
// writes nothing when the row says so already.
func (r *Repository) SetServerKind(ctx context.Context, id, kind string) error {
	return r.store.Write(ctx, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx,
			`UPDATE accounts SET server_kind = ? WHERE id = ? AND server_kind IS NOT ?`, kind, id, kind)
		if err != nil {
			return fmt.Errorf("account: record the server's kind: %w", err)
		}
		return nil
	})
}

// SetFolderOverrides records which folder plays which role, when the server
// does not say and the name table guesses wrong.
func (r *Repository) SetFolderOverrides(ctx context.Context, id string, overrides map[string]string) error {
	if overrides == nil {
		overrides = map[string]string{}
	}
	encoded, err := json.Marshal(overrides)
	if err != nil {
		return fmt.Errorf("account: encode folder overrides: %w", err)
	}
	now := r.now().Unix()
	err = r.store.Write(ctx, func(tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx,
			`UPDATE accounts SET folder_overrides = ?, updated_at = ? WHERE id = ?`,
			string(encoded), now, id)
		if err != nil {
			return fmt.Errorf("account: set folder overrides: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("account: set folder overrides: %w", err)
		}
		if n == 0 {
			return ErrNotFound
		}
		return nil
	})
	if err != nil {
		return err
	}
	// The roles the engine resolved from the old overrides are wrong now.
	r.committed(nil, id)
	return nil
}

// SavePassword seals an IMAP password.
func (r *Repository) SavePassword(ctx context.Context, id, password string) error {
	return r.saveCredential(ctx, id, "password", []byte(password))
}

// SaveToken seals an OAuth token.
//
// The whole token is stored, not only the refresh half: the access token is
// usually still good after a restart, and keeping it avoids a refresh — and a
// rotation — every time the daemon comes up.
func (r *Repository) SaveToken(ctx context.Context, id string, token *oauth2.Token) error {
	// The struct does hold secrets; that is the point. It is serialised only
	// to be sealed on the next line, and never written anywhere else.
	//nolint:gosec // G117: the result is encrypted before it reaches disk
	encoded, err := json.Marshal(token)
	if err != nil {
		return fmt.Errorf("account: encode token: %w", err)
	}
	return r.saveCredential(ctx, id, "oauth_token", encoded)
}

// saveCredential seals a credential under ctx, which bounds the sealer's
// call as well as the write, and stores it.
func (r *Repository) saveCredential(ctx context.Context, id, field string, plaintext []byte) error {
	sealed, err := r.sealer.Seal(ctx, secrets.Credential(id, field), plaintext)
	if err != nil {
		return fmt.Errorf("account: seal %s: %w", field, err)
	}
	now := r.now().Unix()
	return r.store.Write(ctx, func(tx *sql.Tx) error {
		return r.putCredential(ctx, tx, id, field, sealed, now)
	})
}

// putCredential stores a sealed credential, with the key id its envelope
// names beside it: 0 for one no keyring key sealed.
func (r *Repository) putCredential(ctx context.Context, tx *sql.Tx, id, field string, sealed []byte, now int64) error {
	keyID, err := secrets.KeyID(sealed)
	if err != nil {
		return fmt.Errorf("account: store %s: %w", field, err)
	}
	_, err = tx.ExecContext(ctx,
		`INSERT INTO credentials(account_id, field, keyid, ciphertext, updated_at)
		 VALUES (?, ?, ?, ?, ?)
		 ON CONFLICT(account_id, field) DO UPDATE SET
		   keyid = excluded.keyid, ciphertext = excluded.ciphertext, updated_at = excluded.updated_at`,
		id, field, keyID, sealed, now)
	if store.IsForeignKey(err) {
		return ErrNotFound
	}
	if err != nil {
		return fmt.Errorf("account: store %s: %w", field, err)
	}
	return nil
}

// Password reads a sealed IMAP password.
func (r *Repository) Password(ctx context.Context, id string) (string, error) {
	plaintext, err := r.credential(ctx, id, "password")
	if err != nil {
		return "", err
	}
	return string(plaintext), nil
}

// Token reads a sealed OAuth token.
func (r *Repository) Token(ctx context.Context, id string) (*oauth2.Token, error) {
	plaintext, err := r.credential(ctx, id, "oauth_token")
	if err != nil {
		return nil, err
	}
	var token oauth2.Token
	if err := json.Unmarshal(plaintext, &token); err != nil {
		return nil, fmt.Errorf("account: decode stored token: %w", err)
	}
	return &token, nil
}

func (r *Repository) credential(ctx context.Context, id, field string) ([]byte, error) {
	var ciphertext []byte
	err := r.store.Reader().QueryRowContext(ctx,
		`SELECT ciphertext FROM credentials WHERE account_id = ? AND field = ?`, id, field).Scan(&ciphertext)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNoCredentials
	}
	if err != nil {
		return nil, fmt.Errorf("account: read %s: %w", field, err)
	}
	plaintext, err := r.sealer.Open(ctx, secrets.Credential(id, field), ciphertext)
	if errors.Is(err, secrets.ErrSealedElsewhere) {
		// Of the KMS key's own kind: no key given beside it opens this, and
		// no rewrap moves it. What does is the settings that sealed it.
		return nil, fmt.Errorf("account: the stored %s for %s does not open with %s: it was sealed under "+
			"another MAIL_CREDENTIAL_KMS_KEY_ARN or another MAIL_ENV; set both back to the values that sealed it "+
			"(rewrap-credentials cannot move it), or authorize the mailbox again if that key is lost for good: %w",
			field, id, r.sealer.Describe(), err)
	}
	if secrets.DoesNotOpen(err) {
		// The most likely cause by far is a key that is not configured, and
		// saying so saves a long hunt.
		return nil, fmt.Errorf("account: the stored %s for %s does not open with the configured keys "+
			"(sealing with %s; is the key it was sealed with among them?): %w", field, id, r.sealer.Describe(), err)
	}
	if err != nil {
		// The sealer could not try, which says nothing about the key.
		return nil, fmt.Errorf("account: open the stored %s for %s: %w", field, id, err)
	}
	return plaintext, nil
}

// PendingFlow is a consent flow the daemon is waiting on.
type PendingFlow struct {
	State     string
	AccountID string
	// OwnerUserID is who started the flow; empty for an instance key. A
	// redirect is only accepted from the same caller, and that is checked
	// before its code is exchanged: otherwise anyone could start a flow, send
	// the provider's page to somebody else, and have that person's consent
	// attach their mailbox to an account the sender controls.
	OwnerUserID string
	Flow        FlowKind
	Verifier    string
	RedirectURI string
	DeviceCode  string
	ExpiresAt   time.Time
}

const pendingColumns = `state, account_id, coalesce(owner_user_id, ''), flow, pkce_verifier, redirect_uri,
	device_code, expires_at`

// SaveFlow records a flow in progress, in the place of any its account had.
func (r *Repository) SaveFlow(ctx context.Context, f PendingFlow) error {
	return r.store.Write(ctx, func(tx *sql.Tx) error { return saveFlowTx(ctx, tx, f) })
}

func saveFlowTx(ctx context.Context, tx *sql.Tx, f PendingFlow) error {
	if _, err := tx.ExecContext(ctx, `DELETE FROM oauth_pending WHERE account_id = ?`, f.AccountID); err != nil {
		return fmt.Errorf("account: drop pending flows: %w", err)
	}
	_, err := tx.ExecContext(ctx,
		`INSERT INTO oauth_pending(state, account_id, owner_user_id, flow, pkce_verifier, redirect_uri,
		 device_code, expires_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		f.State, f.AccountID, nullable(f.OwnerUserID), string(f.Flow), f.Verifier, f.RedirectURI,
		f.DeviceCode, f.ExpiresAt.Unix())
	if err != nil {
		return fmt.Errorf("account: record pending flow: %w", err)
	}
	return nil
}

// openFlow is SaveFlow for an attempt that starts, in one transaction with
// what its account says of it: one that failed or lost its grant waits for
// this attempt now, and one that works keeps working while it runs. Were the
// two apart, an attempt dropped with whoever started it in between
// (store.EndAttemptsTx) would leave its account waiting for nothing. A
// removed account opens none (ErrNotFound). The events are the caller's to
// publish (committed).
func (r *Repository) openFlow(ctx context.Context, f PendingFlow) ([]events.Event, error) {
	at := r.now()
	var evs []events.Event
	err := r.store.Write(ctx, func(tx *sql.Tx) error {
		previous, err := liveStateTx(ctx, tx, f.AccountID)
		if err != nil {
			return err
		}
		if err := saveFlowTx(ctx, tx, f); err != nil {
			return err
		}
		if previous != StateNeedsReauth && previous != StateError {
			return nil
		}
		evs, err = r.moveTx(ctx, tx, f.AccountID, previous, StatePendingAuth, "", at)
		return err
	})
	if err != nil {
		return nil, err
	}
	return evs, nil
}

// TakeFlow reads a pending flow and removes it, so a redirect cannot be
// replayed. It is for the daemon's own listeners, which caught the redirect
// themselves and so have no caller to match; a redirect handed in over the
// API goes through TakeOwnedFlow.
func (r *Repository) TakeFlow(ctx context.Context, state string) (PendingFlow, error) {
	return r.takeFlow(ctx, state, nil, nil)
}

// TakeOwnedFlow is TakeFlow for the caller who started the flow. A flow
// somebody else started is reported as not found and left exactly where it
// was: not consumed, so the person it belongs to can still finish it, and its
// code never exchanged.
func (r *Repository) TakeOwnedFlow(ctx context.Context, state, ownerUserID string) (PendingFlow, error) {
	return r.takeFlow(ctx, state, &ownerUserID, nil)
}

// takeFlow takes a flow, whoever started it when owner is nil. taken, when it
// is not nil, is told of it inside the transaction that takes it, which it
// must not write to: a write that comes after this one then finds the flow's
// row gone and taken known, never one without the other.
func (r *Repository) takeFlow(ctx context.Context, state string, owner *string, taken func(PendingFlow)) (PendingFlow, error) {
	var f PendingFlow
	err := r.store.Write(ctx, func(tx *sql.Tx) error {
		var err error
		f, err = scanFlow(tx.QueryRowContext(ctx, `DELETE FROM oauth_pending
			WHERE state = ?1 AND (?2 IS NULL OR coalesce(owner_user_id, '') = ?2)
			RETURNING `+pendingColumns, state, owner))
		if err == nil && taken != nil {
			taken(f)
		}
		return err
	})
	if err != nil {
		return PendingFlow{}, err
	}
	if r.now().After(f.ExpiresAt) {
		return f, fmt.Errorf("%w at %s; start again", ErrFlowExpired, f.ExpiresAt.Format(time.RFC3339))
	}
	return f, nil
}

// OwnedFlow reads a pending flow the caller started, without consuming it.
func (r *Repository) OwnedFlow(ctx context.Context, state, ownerUserID string) (PendingFlow, error) {
	f, err := scanFlow(r.store.Reader().QueryRowContext(ctx,
		`SELECT `+pendingColumns+` FROM oauth_pending WHERE state = ? AND coalesce(owner_user_id, '') = ?`,
		state, ownerUserID))
	if err != nil {
		return PendingFlow{}, err
	}
	if r.now().After(f.ExpiresAt) {
		return f, fmt.Errorf("%w at %s; start again", ErrFlowExpired, f.ExpiresAt.Format(time.RFC3339))
	}
	return f, nil
}

func scanFlow(row scanner) (PendingFlow, error) {
	var (
		f       PendingFlow
		flow    string
		expires int64
	)
	err := row.Scan(&f.State, &f.AccountID, &f.OwnerUserID, &flow, &f.Verifier, &f.RedirectURI,
		&f.DeviceCode, &expires)
	if errors.Is(err, sql.ErrNoRows) {
		return PendingFlow{}, ErrNotFound
	}
	if err != nil {
		return PendingFlow{}, fmt.Errorf("account: read pending flow: %w", err)
	}
	f.Flow = FlowKind(flow)
	f.ExpiresAt = time.Unix(expires, 0).UTC()
	return f, nil
}

// sweepFlows removes expired flows and returns them, which the caller records
// as failed: an attempt that simply ran out of time is the most common way
// consent fails, and a web flow has nothing else waiting on it that would
// notice.
func (r *Repository) sweepFlows(ctx context.Context) ([]store.Attempt, error) {
	var expired []store.Attempt
	err := r.store.Write(ctx, func(tx *sql.Tx) error {
		rows, err := tx.QueryContext(ctx,
			`DELETE FROM oauth_pending WHERE expires_at < ? RETURNING account_id, state`, r.now().Unix())
		if err != nil {
			return fmt.Errorf("account: sweep pending flows: %w", err)
		}
		//nolint:errcheck // read to the end below; a close failure changes nothing
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var a store.Attempt
			if err := rows.Scan(&a.AccountID, &a.State); err != nil {
				return fmt.Errorf("account: sweep pending flows: %w", err)
			}
			expired = append(expired, a)
		}
		if err := rows.Err(); err != nil {
			return fmt.Errorf("account: sweep pending flows: %w", err)
		}
		return nil
	})
	return expired, err
}

// SaveGrant stores the token a consent produced, which client issued it, and
// that the account is now active — in one transaction, so the account can
// never hold a token together with the name of a client that cannot refresh
// it. A removed account stores nothing (ErrNotFound): a consent finishing
// after the removal leaves it as it was. A token source refreshing a grant
// is another thing: it records a rotated token on a removed account too
// (SaveToken), which a recovery needs.
func (r *Repository) SaveGrant(ctx context.Context, id string, token *oauth2.Token, client string) error {
	_, err := r.saveGrant(ctx, id, token, client, nil)
	return err
}

// saveGrant is SaveGrant with a check run first in its transaction, under
// ctx, the write's own context; nil checks nothing. It answers whether the
// grant is the first credential the mailbox stored, read in its write
// before the credential is: a credential goes only with its mailbox, so a
// mailbox has a first grant once, and of two writes the second never sees
// itself as one.
func (r *Repository) saveGrant(ctx context.Context, id string, token *oauth2.Token, client string,
	also func(context.Context, *sql.Tx) error,
) (bool, error) {
	//nolint:gosec // G117: the result is encrypted before it reaches disk
	encoded, err := json.Marshal(token)
	if err != nil {
		return false, fmt.Errorf("account: encode token: %w", err)
	}
	sealed, err := r.sealer.Seal(ctx, secrets.Credential(id, "oauth_token"), encoded)
	if err != nil {
		return false, fmt.Errorf("account: seal oauth_token: %w", err)
	}
	at := r.now()
	now := at.Unix()
	var (
		evs   []events.Event
		first bool
	)
	err = r.store.Write(ctx, func(tx *sql.Tx) error {
		if also != nil {
			if err := also(ctx, tx); err != nil {
				return err
			}
		}
		previous, err := liveStateTx(ctx, tx, id)
		if err != nil {
			return err
		}
		if err := tx.QueryRowContext(ctx, `SELECT NOT EXISTS (SELECT 1 FROM credentials WHERE account_id = ?)`,
			id).Scan(&first); err != nil {
			return fmt.Errorf("account: read whether a mailbox connected: %w", err)
		}
		if err := r.putCredential(ctx, tx, id, "oauth_token", sealed, now); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE accounts SET oauth_client = ?, state = ?, state_reason = '', state_changed_at = ?, updated_at = ?
			  WHERE id = ?`, client, string(StateActive), now, now, id); err != nil {
			return fmt.Errorf("account: record grant: %w", err)
		}
		evs, err = r.journalState(ctx, tx, id, previous, StateActive, "", at)
		return err
	})
	if err != nil {
		return false, err
	}
	// Told even when the account was already active: the grant under it is
	// new, and a worker holding a connection opened with the old one should
	// know.
	r.committed(evs, id)
	return first, nil
}

// replacePassword stores a password a login proved, in the place of the one a
// password mailbox has, in one transaction: also runs first in it, under ctx,
// the write's own context (nil checks nothing); the account is active, which
// it was, and what its old password's failures left of its passes is cleared.
// A removed account stores nothing (ErrNotFound), and neither does one that
// signs in with its provider (ErrNotPassword). Nothing of its consent, its
// pause or hold, its index, its key or its grants is read or written.
//
// The events are the caller's to publish (committed), once it forgot the
// mailbox built with the old password: a worker told before that would find
// it.
func (r *Repository) replacePassword(ctx context.Context, id, password string,
	also func(context.Context, *sql.Tx) error,
) ([]events.Event, error) {
	sealed, err := r.sealer.Seal(ctx, secrets.Credential(id, "password"), []byte(password))
	if err != nil {
		return nil, fmt.Errorf("account: seal password: %w", err)
	}
	at := r.now()
	now := at.Unix()
	var evs []events.Event
	err = r.store.Write(ctx, func(tx *sql.Tx) error {
		if also != nil {
			if err := also(ctx, tx); err != nil {
				return err
			}
		}
		previous, err := liveStateTx(ctx, tx, id)
		if err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx,
			`UPDATE accounts SET state = ?1, state_reason = '',
			        state_changed_at = CASE WHEN state = ?1 THEN state_changed_at ELSE ?2 END, updated_at = ?2
			  WHERE id = ?3 AND auth_kind = 'password'`, string(StateActive), now, id)
		if err != nil {
			return fmt.Errorf("account: record a new password: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("account: record a new password: %w", err)
		}
		if n == 0 {
			return ErrNotPassword
		}
		if err := r.putCredential(ctx, tx, id, "password", sealed, now); err != nil {
			return err
		}
		if err := store.EndRefusalTx(ctx, tx, id); err != nil {
			return err
		}
		evs, err = r.journalState(ctx, tx, id, previous, StateActive, "", at)
		return err
	})
	if err != nil {
		return nil, err
	}
	return evs, nil
}

// Transition moves an account to a new state, but only from one of the
// states given, and reports whether it moved. Each consent path changes only
// what is its own: a failed re-consent must not stop an account that works,
// and a failure arriving late must not undo a success that got there first.
func (r *Repository) Transition(ctx context.Context, id string, from []State, to State, reason string) (bool, error) {
	return r.transition(ctx, id, from, to, reason, nil)
}

// failAttempt moves an account whose consent attempt failed from pending_auth
// to error, unless the account waits for a newer one: whoever records a
// failure has taken its own attempt's row first, so a row still there is an
// attempt started since, and alone says that none was started and taken
// since, finishing now. Both are read in the transaction that moves the
// account, so an attempt starting meanwhile is seen or comes after, and then
// puts the account back to pending_auth itself (openFlow). A removed account
// is left as it was, as a grant that finishes after the removal leaves it
// (SaveGrant): its recovery says that it has to be authorized again.
func (r *Repository) failAttempt(ctx context.Context, id, reason string, alone func() bool) (bool, error) {
	return r.transition(ctx, id, []State{StatePendingAuth}, StateError, reason,
		func(ctx context.Context, tx *sql.Tx) (bool, error) {
			var waits bool
			if err := tx.QueryRowContext(ctx, `SELECT a.removed_at = 0
				  AND NOT EXISTS (SELECT 1 FROM oauth_pending p WHERE p.account_id = a.id)
				FROM accounts a WHERE a.id = ?`, id).Scan(&waits); err != nil {
				return false, fmt.Errorf("account: read whether another attempt is open: %w", err)
			}
			return waits && alone(), nil
		})
}

// endInterruptedAttempts moves every live account that connected once, waits
// in pending_auth and has no attempt open to error, for the reason of an
// attempt that expired, and returns them (store.EndInterruptedTx).
func (r *Repository) endInterruptedAttempts(ctx context.Context) ([]string, error) {
	var (
		ids []string
		evs []events.Event
	)
	err := r.store.Write(ctx, func(tx *sql.Tx) error {
		var err error
		ids, evs, err = store.EndInterruptedTx(ctx, tx, nil, r.now())
		return err
	})
	if err != nil {
		return nil, err
	}
	r.committed(evs, ids...)
	return ids, nil
}

// transition is Transition, asking may, when it is not nil, inside its
// transaction, and moving nothing when it says no.
func (r *Repository) transition(ctx context.Context, id string, from []State, to State, reason string,
	may func(context.Context, *sql.Tx) (bool, error),
) (bool, error) {
	if len(from) == 0 {
		return false, nil
	}
	at := r.now()
	var (
		moved bool
		evs   []events.Event
	)
	err := r.store.Write(ctx, func(tx *sql.Tx) error {
		// Read, then write, in one immediate transaction: nothing can change
		// the state in between, and the event names where it really came from.
		previous, err := currentStateTx(ctx, tx, id)
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		allowed := false
		for _, s := range from {
			if s == previous {
				allowed = true
				break
			}
		}
		if allowed && may != nil {
			if allowed, err = may(ctx, tx); err != nil {
				return err
			}
		}
		if !allowed {
			return nil
		}
		moved = true
		evs, err = r.moveTx(ctx, tx, id, previous, to, reason, at)
		return err
	})
	if err != nil {
		return false, err
	}
	if len(evs) > 0 {
		r.committed(evs, id)
	}
	return moved, nil
}

// moveTx moves an account that is in from to state to, inside tx, and
// journals it. The events are the caller's to publish.
func (r *Repository) moveTx(ctx context.Context, tx *sql.Tx, id string, from, to State, reason string, at time.Time,
) ([]events.Event, error) {
	if _, err := tx.ExecContext(ctx,
		`UPDATE accounts SET state = ?1, state_reason = ?2, state_changed_at = ?3, updated_at = ?3 WHERE id = ?4`,
		string(to), reason, at.Unix(), id); err != nil {
		return nil, fmt.Errorf("account: change state: %w", err)
	}
	return r.journalState(ctx, tx, id, from, to, reason, at)
}

type scanner interface {
	Scan(dest ...any) error
}

func scanAccount(row scanner) (Account, error) {
	var (
		a                                   Account
		kind, overrides                     string
		lastOK, nextRetry, created, updated int64
		removed, purgeAfter, held, paused   int64
		saveSent                            int
	)
	err := row.Scan(&a.ID, &a.WorkspaceID, &a.Email, &a.DisplayName, &kind, &a.AuthKind, &a.IMAPHost, &a.IMAPPort,
		&a.SMTPHost, &a.SMTPPort, &a.SMTPTLS, &a.LoginUser, &a.Tenant, &a.OwnerUserID, &a.OAuthClient,
		&a.SyncTier, &a.SyncTierResolved,
		&saveSent, &a.InitialDays, &overrides, &a.State, &a.StateReason,
		&lastOK, &a.LastError, &a.ConsecutiveFailures, &nextRetry, &created, &updated,
		&a.LinkedBy, &a.SyncConsent.At, &a.SyncConsent.By, &a.SyncConsent.Version, &a.SyncConsent.Migrated,
		&removed, &a.RemovedBy, &purgeAfter, &held, &paused, &a.SyncPausedBy, &a.Connected, &a.ServerKind)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return Account{}, err
		}
		return Account{}, fmt.Errorf("account: scan: %w", err)
	}
	a.Provider = provider.Kind(kind)
	a.SaveSentCopy = saveSent != 0
	a.LastOKAt = unixOrZero(lastOK)
	a.NextRetryAt = unixOrZero(nextRetry)
	a.CreatedAt = unixOrZero(created)
	a.UpdatedAt = unixOrZero(updated)
	a.RemovedAt = unixOrZero(removed)
	a.PurgeAfter = unixOrZero(purgeAfter)
	a.SyncHeldAt = unixOrZero(held)
	a.SyncPausedAt = unixOrZero(paused)
	a.FolderOverrides = map[string]string{}
	if strings.TrimSpace(overrides) != "" {
		if err := json.Unmarshal([]byte(overrides), &a.FolderOverrides); err != nil {
			return Account{}, fmt.Errorf("account: decode folder overrides: %w", err)
		}
	}
	return a, nil
}

func unixOrZero(v int64) time.Time {
	if v == 0 {
		return time.Time{}
	}
	return time.Unix(v, 0).UTC()
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// nullable stores an empty string as NULL, for the optional foreign keys.
func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func orDefault(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

// both runs two checks in order, under the context it is given, either of
// which may be nil.
func both(first, second func(context.Context, *sql.Tx) error) func(context.Context, *sql.Tx) error {
	switch {
	case first == nil:
		return second
	case second == nil:
		return first
	}
	return func(ctx context.Context, tx *sql.Tx) error {
		if err := first(ctx, tx); err != nil {
			return err
		}
		return second(ctx, tx)
	}
}
