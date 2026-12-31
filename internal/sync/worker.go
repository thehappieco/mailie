package sync

import (
	"context"
	"errors"
	"log/slog"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"time"

	"github.com/thehappieco/mailie/internal/account"
	"github.com/thehappieco/mailie/internal/obs"
	"github.com/thehappieco/mailie/internal/provider"
	"github.com/thehappieco/mailie/internal/store"
)

// worker syncs one account for as long as it may.
//
// Its sync loop owns the "sync" connection and everything about the account's
// progress: it connects, lists folders, runs passes, and on failure backs off
// and connects again. The idle loop is a child of each sync connection: it
// parks a second connection in IDLE on the inbox and turns what it hears into
// signals for the sync loop, and it goes when the sync connection goes, so one
// backoff governs the account and a refused login is never retried twice as
// often.
type worker struct {
	m    *Manager
	id   string
	ctx  context.Context
	stop context.CancelFunc
	done chan struct{}
	// prev is the previous worker's done, which must be closed before this
	// one dials. done is closed only after prev is, so each worker's done
	// covers every earlier worker for the account.
	prev <-chan struct{}

	signals chan struct{}

	mu           sync.Mutex
	inboxDirty   bool
	inboxExpunge bool
	triggerAll   bool
	rediscover   bool
	nudged       bool
	backoff      bool
	tier         string

	idleUp atomic.Bool

	// renumberings are the folders whose UIDVALIDITY changed, by id. Owned by
	// the sync loop, and longer than any one connection.
	renumberings map[int64]renumbering

	// resumes is a worker the engine's own start began: it goes on with the
	// wait the account was in when the last one stopped.
	resumes bool

	// Retry bookkeeping, owned by the sync loop. began is when the last
	// connection did.
	failures    int
	began       time.Time
	lastOKWrite time.Time
	recordedBad bool
}

func newWorker(parent context.Context, m *Manager, id string, prev <-chan struct{}) *worker {
	ctx, cancel := context.WithCancel(parent)
	w := &worker{
		m: m, id: id, ctx: ctx, stop: cancel, done: make(chan struct{}), prev: prev,
		signals:      make(chan struct{}, 1),
		renumberings: map[int64]renumbering{},
	}
	return w
}

func (w *worker) cancel() { w.stop() }

// poke wakes the sync loop without blocking.
func (w *worker) poke() {
	select {
	case w.signals <- struct{}{}:
	default:
	}
}

// idleSignal is the idle loop saying the inbox changed.
func (w *worker) idleSignal(expunge bool) {
	w.mu.Lock()
	w.inboxDirty = true
	if expunge {
		w.inboxExpunge = true
	}
	w.mu.Unlock()
	w.poke()
}

func (w *worker) trigger() {
	w.mu.Lock()
	w.triggerAll = true
	w.rediscover = true
	w.mu.Unlock()
	w.poke()
}

func (w *worker) nudge() {
	w.mu.Lock()
	w.nudged = true
	w.rediscover = true
	w.mu.Unlock()
	w.poke()
}

// signalsSeen is what the sync loop has been asked to do since it last
// looked.
type signalsSeen struct {
	inbox, inboxExpunge, all, rediscover bool
}

func (w *worker) takeSignals() signalsSeen {
	w.mu.Lock()
	defer w.mu.Unlock()
	s := signalsSeen{inbox: w.inboxDirty, inboxExpunge: w.inboxExpunge, all: w.triggerAll, rediscover: w.rediscover}
	w.inboxDirty, w.inboxExpunge, w.triggerAll, w.rediscover = false, false, false, false
	return s
}

func (w *worker) takeNudge() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	n := w.nudged
	w.nudged = false
	return n
}

// nudgePending reports whether a nudge waits to be taken, and leaves it.
func (w *worker) nudgePending() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.nudged
}

func (w *worker) setBackoff(on bool) {
	w.mu.Lock()
	w.backoff = on
	w.mu.Unlock()
}

func (w *worker) backingOff() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.backoff
}

func (w *worker) setTier(tier string) {
	w.mu.Lock()
	w.tier = tier
	w.mu.Unlock()
}

func (w *worker) currentTier() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.tier
}

// run is the sync loop: connect, sync until the connection fails, back off,
// again — until the worker is stopped.
func (w *worker) run(ctx context.Context) {
	defer close(w.done)
	if w.prev != nil {
		select {
		case <-w.prev:
		case <-ctx.Done():
			// Stopped before it dialed. Its done still waits for the worker
			// before it, which has been stopped too and logs out within its
			// own timeouts: the next worker waits only on this one's done,
			// and must not dial while any earlier one still holds a
			// connection. Sync toggled off and on twice in a row would
			// otherwise open a fourth.
			<-w.prev
			return
		}
	}
	log := w.m.log.With("account", w.id)
	w.resume(ctx)
	for ctx.Err() == nil {
		w.began = w.m.opts.Now()
		err := w.connected(ctx)
		if ctx.Err() != nil {
			return
		}
		w.forgive()
		if errors.Is(err, store.ErrNotEligible) {
			// Consent withdrawn, the account disabled or removed while a pass
			// was writing: nothing was stored, and the manager stops this
			// worker as soon as it looks. Until then, wait.
			w.m.Reconcile(w.id)
			w.wait(ctx, w.m.opts.EligibilityInterval)
			continue
		}
		if errors.Is(err, provider.ErrAuthFailed) && w.nudgePending() {
			// The account changed after this login began, as it does when
			// its password is replaced: what the server refused may be what
			// it signed in with before, and says nothing of what it has now
			// (store.PasswordRefused counts the refusals in a row). It is not
			// recorded, and the next connection, the nudge's own, starts at
			// once.
			log.Info("a login was refused while the account changed; signing in again", "server", provider.ServerReply(err))
			continue
		}
		if errors.Is(err, errNarrowing) {
			// Not a connection that failed: the next one asks for less, and
			// what is not to blame comes in as soon as it would have.
			w.wait(ctx, exponential(w.m.opts.BackoffBase, w.m.opts.BackoffBase, 0))
			continue
		}
		delay := w.retryDelay(err)
		class := provider.Class(err)
		now := w.m.opts.Now()
		level, msg := failureLog(err, w.failures)
		log.Log(ctx, level, msg, "class", class, "retry_in", delay.Round(time.Second),
			"attempt", w.failures, "err", err, "server", provider.ServerReply(err))
		if _, rerr := w.m.store.RecordSyncFailure(ctx, w.id, class, now.Add(delay)); rerr != nil && ctx.Err() == nil {
			log.Warn("recording a sync failure failed", "err", rerr)
		}
		w.recordedBad = true
		w.backOff(ctx, delay)
	}
}

// backOff waits out a failure, and says meanwhile that it does.
func (w *worker) backOff(ctx context.Context, d time.Duration) {
	w.setBackoff(true)
	w.wait(ctx, d)
	w.setBackoff(false)
}

// resume goes on with a wait that a stop of the daemon cut short, and with the
// count of failures it came of: a server that ends every connection, or the
// daemon itself, is not met by all of them again the moment it starts.
func (w *worker) resume(ctx context.Context) {
	if !w.resumes {
		return
	}
	acct, err := w.m.accounts.Get(ctx, w.id)
	if err != nil {
		return // the connection asks again, and says why
	}
	left := min(acct.NextRetryAt.Sub(w.m.opts.Now()), w.m.opts.LongBackoff)
	if acct.NextRetryAt.IsZero() || left <= 0 {
		return
	}
	w.failures, w.recordedBad = acct.ConsecutiveFailures, true
	if left > w.m.opts.BackoffMax {
		// Every login that worked ended the count on the row, and not the waits
		// of a server that ends the connection right after it.
		w.failures = max(w.failures, stubbornFailures)
	}
	w.backOff(ctx, left)
}

// failureLog is how a failed sync connection is logged, by what failed and
// its place in a run of failures (1 for the first since the backoff reset).
// The server ending the connection (provider.ErrServerEnded) is routine —
// Gmail ends an OAuth session after about the token's lifetime, and some
// hosts close every connection after a few hours — so the first one is
// INFO. One that happens again right after reconnecting is a WARN, and so is
// every other failure from the first, a connection closed any other way
// included: a timeout, a dial refused, or a response go-imap could not
// parse, which ends the connection each time it comes and must not pass for
// routine.
func failureLog(err error, attempt int) (slog.Level, string) {
	if errors.Is(err, provider.ErrServerEnded) && attempt <= 1 {
		return slog.LevelInfo, "the server closed the connection; reconnecting"
	}
	return slog.LevelWarn, "account sync failed; retrying later"
}

// wait sleeps for d, or until the worker stops, or until the manager nudges
// it because the account changed. Signals from triggers do not end it.
func (w *worker) wait(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			return
		case <-w.signals:
			if w.takeNudge() {
				return
			}
		}
	}
}

// forgive lowers the count of failures for the connection that ended, whatever
// ended it, by how long it lasted. Not by the time since the last failure, or
// the longest waits would end the count that made them so long. One that lasted
// BackoffReset forgives them all; before that, one that lasted paysBack forgives
// one for each, of the ones that still made a difference, and the one that its
// own end may add.
func (w *worker) forgive() {
	switch lasted := w.m.opts.Now().Sub(w.began); {
	case lasted > w.m.opts.BackoffReset:
		w.failures = 0
	case lasted >= paysBack:
		w.failures = max(0, min(w.failures, stubbornFailures)-1-int(lasted/paysBack))
	}
}

// retryDelay is how long to wait after a failed connection, by what failed.
func (w *worker) retryDelay(err error) time.Duration {
	delay := w.delayAfter(err, w.failures)
	w.failures++
	return delay
}

// delayAfter is retryDelay for the failure that n others came before.
func (w *worker) delayAfter(err error, n int) time.Duration {
	o := w.m.opts
	switch {
	case errors.Is(err, provider.ErrNeedsReauth), errors.Is(err, provider.ErrAuthFailed),
		errors.Is(err, provider.ErrNotConnected):
		// A person has to act, or the server is refusing the mailbox for
		// reasons of its own: retrying soon only adds refused logins. A
		// grant found dead moves the account to needs_reauth, and the
		// manager stops this worker before the wait is over.
		return o.LongBackoff
	case errors.Is(err, provider.ErrTooManyConnections):
		w.m.closeInteractive(w.id, nil)
		return o.TooManyBackoff
	case errors.Is(err, provider.ErrRateLimited):
		return max(o.RateLimitMin, exponential(o.BackoffBase, o.BackoffMax, n))
	case n >= stubbornFailures:
		// Failing for a while now: keep trying, but only as often as a
		// refusal a person has to fix. The account stays active — its state
		// is what makes it eligible — and says why in last_error.
		return o.LongBackoff
	}
	return exponential(o.BackoffBase, o.BackoffMax, n)
}

const (
	// stubbornFailures is how many failures in a row, with no connection between
	// them that lasted, move the retries to the long interval.
	stubbornFailures = 10
	// paysBack is how much of a connection makes up for one failure. A server
	// that serves for minutes and then ends the connection is met again within
	// seconds; one that ends it at once is not.
	paysBack = 2 * time.Minute
)

// exponential is base·2ⁿ capped at limit, with ±20 % jitter so a server
// restart does not bring every account back in the same second.
func exponential(base, limit time.Duration, n int) time.Duration {
	d := base
	for i := 0; i < n && d < limit; i++ {
		d *= 2
	}
	d = min(d, limit)
	jitter := time.Duration(float64(d) * 0.2 * (2*rand.Float64() - 1)) //nolint:gosec // G404: jitter, not a secret
	return max(d+jitter, time.Millisecond)
}

// errPanicked is a connection a panic of this side ended. What panicked is in
// the log, by its type and stack (obs.Panicked): its text may hold a server's
// words, and this error is logged and classed as any other.
var errPanicked = errors.New("sync: a connection ended in a panic")

// connected runs one sync connection from dial to failure. A panic is caught
// and becomes an error: one account's bug must not take the daemon down,
// and a reconnection is the right answer to not knowing what state a
// connection was left in.
func (w *worker) connected(ctx context.Context) (err error) {
	defer func() {
		if p := recover(); p != nil {
			obs.Panicked(w.m.log, "account sync panicked; reconnecting", p, "account", w.id)
			err = errPanicked
		}
	}()
	// A nudge asks for a fresh start, and this is one.
	w.takeNudge()
	acct, err := w.m.accounts.Get(ctx, w.id)
	if err != nil {
		return err
	}
	mb, err := w.m.mailboxes(ctx, w.id)
	if err != nil {
		return err
	}
	openCtx, cancel := context.WithTimeout(ctx, w.m.opts.OpenTimeout)
	sess, err := mb.Open(openCtx, provider.RoleSync)
	cancel()
	if err != nil {
		return err
	}
	//nolint:errcheck // closing a connection we are done with; nothing to act on
	defer func() { _ = sess.Close() }()
	defer w.endsWith(ctx, sess)()

	caps := sess.Caps()
	tier := chooseTier(acct.SyncTier, caps)
	w.setTier(tier)
	if tier != acct.SyncTierResolved {
		if err := w.m.accounts.SetResolvedTier(ctx, w.id, tier); err != nil {
			return err
		}
	}
	// What the server is, as the send path would find it: kept for what an
	// extension reports of the mailbox (account.Account.ServerKind).
	if kind := account.ServerKindOf(caps, acct.IMAPHost); kind != acct.ServerKind {
		if err := w.m.accounts.SetServerKind(ctx, w.id, kind); err != nil {
			return err
		}
	}

	p := newPass(w, sess, acct, mb, tier)
	if err := p.discover(ctx); err != nil {
		return err
	}
	// Logged in and listed: whatever failed before is over, and the account
	// row should stop saying so now rather than after the first round.
	w.recordOK(ctx)

	// The idle connection lives inside this one: when the sync connection
	// fails, the idle one is logged out before the backoff starts.
	idleCtx, stopIdle := context.WithCancel(ctx)
	idleDone := make(chan struct{})
	defer func() {
		stopIdle()
		<-idleDone
	}()
	if caps.Idle {
		go func() {
			defer close(idleDone)
			defer func() {
				if p := recover(); p != nil {
					obs.Panicked(w.m.log, "watching the inbox panicked; it is polled instead", p, "account", w.id)
				}
			}()
			w.idleLoop(idleCtx, mb)
		}()
	} else {
		close(idleDone)
	}
	return p.loop(ctx)
}

// endsWith closes a session that is still at work a while after ctx ended,
// until it is called off. A command runs to its answer whether or not anybody
// still wants it, and a server may never give one: what an account that stopped
// had open must not wait for that.
func (w *worker) endsWith(ctx context.Context, sess provider.Session) (off func() bool) {
	return context.AfterFunc(ctx, func() {
		defer func() {
			if p := recover(); p != nil {
				obs.Panicked(w.m.log, "ending a stopped account's connection panicked", p, "account", w.id)
			}
		}()
		t := time.NewTimer(w.m.opts.IdleStopTimeout)
		defer t.Stop()
		select {
		case <-sess.Closed():
		case <-t.C:
			//nolint:errcheck // whoever is using it learns that it closed
			_ = sess.Close()
		}
	})
}

// renumbering is a folder whose UIDVALIDITY changed. Exchange does that
// unprompted, and following it is a fresh start for the folder, opened again at
// once; a server that does it at every opening would never be left alone.
type renumbering struct {
	times int       // the changes, none of them long after the one before
	until time.Time // when the folder may be opened again, the last one followed
}

const (
	// renumberedApart is how long after a change, and after the wait that came
	// of it, another is a first one again.
	renumberedApart = time.Hour
	// renumberedWait is the most a folder is left for: one that never settles
	// is still looked at a few times a day.
	renumberedWait = 6 * time.Hour
)

// renumbered notes that a folder's UIDVALIDITY changed and was followed. The
// first time the folder goes on at once; then it is left for
// Options.FolderRetry, twice as long each time.
func (w *worker) renumbered(id int64) (left time.Duration) {
	now, r := w.m.opts.Now(), w.renumberings[id]
	if now.Sub(r.until) > renumberedApart {
		r.times = 0
	}
	if r.times > 0 {
		left = min(w.m.opts.FolderRetry<<min(r.times-1, 10), renumberedWait)
	}
	r.times++
	r.until = now.Add(left)
	w.renumberings[id] = r
	return left
}

// recordOK notes on the account that sync is working, at most every
// Options.OKEvery unless a failure was recorded since the last time.
func (w *worker) recordOK(ctx context.Context) {
	now := w.m.opts.Now()
	if !w.recordedBad && now.Sub(w.lastOKWrite) < w.m.opts.OKEvery {
		return
	}
	if err := w.m.store.RecordSyncOK(ctx, w.id, now); err != nil {
		if ctx.Err() == nil {
			w.m.log.Warn("recording a good sync pass failed", "account", w.id, "err", err)
		}
		return
	}
	w.lastOKWrite = now
	w.recordedBad = false
}

// Tiers: how flag changes are found.
const (
	// TierCondStore asks the server for what changed since a modification
	// sequence (CONDSTORE's CHANGEDSINCE). Gmail, Dovecot.
	TierCondStore = "condstore"
	// TierUIDPoll reads flags in windows of UIDs. Exchange, and any server
	// without CONDSTORE.
	TierUIDPoll = "uidpoll"
)

// chooseTier picks the tier from what the server says it can do, never from
// which provider it is. A configured condstore on a server without it falls
// back to polling; there is nothing else it could do.
func chooseTier(configured string, caps provider.Caps) string {
	if configured == TierUIDPoll || !caps.CondStore {
		return TierUIDPoll
	}
	return TierCondStore
}
