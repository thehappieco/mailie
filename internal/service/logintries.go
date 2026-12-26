package service

import (
	"crypto/sha256"
	"errors"
	"strings"
	"time"

	"github.com/thehappieco/mailie/internal/account"
	"github.com/thehappieco/mailie/internal/provider"
	"github.com/thehappieco/mailie/internal/ratelimit"
)

// Tries at a mail server's logins. Adding a password mailbox and giving one a
// new password each log in once with what somebody typed, so each is a guess at
// a mailbox's password, made from this server's address, which the mail server
// counts against it too. What it refuses is bounded here: per mailbox, per
// person and per login, one set of buckets for everybody, however they came to
// ask.

const (
	// refusedPasswords is how many new passwords a mailbox's server may
	// refuse at once, and then in a minute: what a sign-in allows an account
	// (ratelimit.DefaultSignIn). The logins an add tries at one server, under
	// one name, are held to the same.
	refusedPasswords = 5
	// refusedLogins is how many logins mail servers may refuse one person at
	// once, and then in a minute, whichever servers and mailboxes they try.
	refusedLogins = 10
)

// loginTry is one login about to be tried with a password somebody typed. An
// empty field leaves its bucket out.
type loginTry struct {
	// accountID is the mailbox given a new password; empty for an add, whose
	// mailbox is not there yet.
	accountID string
	// userID is the person who asks. The operator is no person, and has no
	// bucket of their own.
	userID string
	// server and loginUser are what an add by a person logs in to, and as
	// whom: the IMAP host typed, or the provider's name when none was. A new
	// password names neither: with it, anybody guessing at an address through
	// adds would keep its owner from giving their mailbox a new password.
	server, loginUser string
}

// loginTries are the buckets, in memory, one set per process.
type loginTries struct {
	mailbox, person, login *ratelimit.Limiter
}

func newLoginTries(now func() time.Time) *loginTries {
	return &loginTries{
		mailbox: ratelimit.New(refusedPasswords, refusedPasswords).WithClock(now),
		person:  ratelimit.New(refusedLogins, refusedLogins).WithClock(now),
		login:   ratelimit.New(refusedPasswords, refusedPasswords).WithClock(now),
	}
}

// take spends a try from every bucket t names, or from none: when one is
// empty, ok is false, what the others gave is given back, and wait is how long
// until each of them has one.
//
// It is spent before the login, so that passwords given side by side cannot
// all be the last one allowed. settle, called once with what came of the
// attempt, gives it back unless the mail server refused the login, or was sent
// one and never answered (provider.ErrLoginUnanswered): a caller who leaves
// before the answer would otherwise guess for free. Accepted, IMAP turned off
// for the account, "come back later", a duplicate, no connection: none of
// them says a password was wrong. An attempt that never settles, as one that
// panicked, stays spent.
func (l *loginTries) take(t loginTry) (settle func(error), wait time.Duration, ok bool) {
	type spent struct {
		in  *ratelimit.Limiter
		key string
	}
	var asked, taken []spent
	if t.accountID != "" {
		asked = append(asked, spent{l.mailbox, t.accountID})
	}
	if t.userID != "" {
		asked = append(asked, spent{l.person, t.userID})
	}
	if t.server != "" && t.loginUser != "" {
		asked = append(asked, spent{l.login, loginKey(t.server, t.loginUser)})
	}
	giveBack := func() {
		for _, s := range taken {
			s.in.Refund(s.key)
		}
	}
	for _, s := range asked {
		allowed, until := s.in.Allow(s.key)
		if allowed {
			taken = append(taken, s)
			continue
		}
		wait = max(wait, until)
	}
	if len(taken) < len(asked) {
		giveBack()
		return nil, wait, false
	}
	return func(err error) {
		if errors.Is(err, account.ErrLoginRefused) || errors.Is(err, provider.ErrLoginUnanswered) {
			return
		}
		giveBack()
	}, 0, true
}

// loginKey names a server and who logs in to it, for a bucket: whatever case
// they were typed in, and as a hash, so that no address sits in the map. At
// Apple's servers a name is one account with any of iCloud's domains, and
// logs in without one too.
func loginKey(server, loginUser string) string {
	host := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(server)), ".")
	name := strings.ToLower(strings.TrimSpace(loginUser))
	if host == account.ICloud && account.IsICloudAddress(name) {
		name = name[:strings.LastIndexByte(name, '@')]
	}
	// A NUL between the two: neither a host nor a provider's name holds one.
	sum := sha256.Sum256([]byte(host + "\x00" + name))
	return string(sum[:])
}
