package sync_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/thehappieco/mailie/internal/provider"
	"github.com/thehappieco/mailie/internal/provider/providertest"
	syncengine "github.com/thehappieco/mailie/internal/sync"
)

func TestAWaitGoesOnOverARestartAndEndsWhenTheMailboxChanges(t *testing.T) {
	// The daemon stopped while the mailbox waited after five failures. Started
	// again, it waits for what was left, and says so. Somebody who asks for a sync
	// does not cut that short, as ever, and a new password does.
	h := newHarness(t, setup{caps: providertest.GmailCaps(), opts: syncengine.Options{LongBackoff: time.Hour}})
	h.box.Deliver("INBOX", mail("a", time.Now().Add(-time.Hour)))
	h.exec(`UPDATE accounts SET last_error = 'connection_closed', consecutive_failures = 5, next_retry_at = ? WHERE id = ?`,
		time.Now().Add(30*time.Minute).Unix(), h.account)
	h.start()
	h.waitFor("the wait", 5*time.Second, func() bool {
		st, err := h.engine.Status(context.Background(), h.account)
		return err == nil && st.State == "backoff"
	})
	if err := h.engine.Trigger(context.Background(), h.account); err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond)
	if n := h.box.CallCount(providertest.MethodOpen); n != 0 {
		t.Errorf("%d connections before the wait was over", n)
	}
	h.engine.Reconcile(h.account)
	h.waitLive()
	h.waitFor("the good pass on the account row", 5*time.Second, func() bool {
		return h.count(`SELECT count(*) FROM accounts WHERE id = ? AND consecutive_failures = 0 AND next_retry_at = 0 AND last_error = ''`, h.account) == 1
	})
}

func TestAWaitThatIsOverOrLongerThanAnyHoldsNoMailboxBack(t *testing.T) {
	// One whose time came while the daemon was off, and one a clock set wrong
	// put years ahead.
	for name, until := range map[string]time.Time{
		"over": time.Now().Add(-time.Minute), "years ahead": time.Now().Add(5 * 365 * 24 * time.Hour),
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, setup{caps: providertest.GmailCaps()})
			h.exec(`UPDATE accounts SET last_error = 'connection_closed', consecutive_failures = 5, next_retry_at = ? WHERE id = ?`,
				until.Unix(), h.account)
			h.start()
			h.waitLive()
		})
	}
}

func TestAnIdleConnectionEndedAsItBeginsIsDialledLessAndLess(t *testing.T) {
	h := newHarness(t, setup{caps: providertest.GmailCaps(), opts: syncengine.Options{BackoffBase: 50 * time.Millisecond, BackoffMax: time.Minute}})
	h.box.FailAlways(providertest.MethodIdle, fmt.Errorf("%w: connection reset by peer", provider.ErrConnClosed))
	h.start()
	h.waitLive()
	h.waitFor("a few of them", 5*time.Second, func() bool { return h.box.Opens(provider.RoleIdle) >= 3 })
	time.Sleep(time.Second)
	// After 50, 100, 200, 400 and 800 ms, and each a fifth more or less.
	if n := h.box.Opens(provider.RoleIdle); n > 7 {
		t.Errorf("%d connections in a second or so", n)
	}
}
