package service_test

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/thehappieco/mailie/internal/account"
	"github.com/thehappieco/mailie/internal/provider"
	"github.com/thehappieco/mailie/internal/provider/providertest"
	"github.com/thehappieco/mailie/internal/service"
)

// The buckets of refused logins, alone (logintries.go): what spends a try,
// what gives it back, and that a try is spent from every bucket or from none.
// What they do to an add and to a new password is signedin_test.go's.

// refusedTries takes and spends n tries of t, each refused by its server.
func refusedTries(t *testing.T, l service.LoginTriesForTest, try service.LoginTryForTest, n int) {
	t.Helper()
	for i := range n {
		settle, wait, ok := l.Take(try)
		if !ok {
			t.Fatalf("try %d of %+v waits %s", i+1, try, wait)
		}
		settle(fmt.Errorf("%w: a server's words", account.ErrLoginRefused))
	}
}

func allowed(l service.LoginTriesForTest, try service.LoginTryForTest) bool {
	settle, _, ok := l.Take(try)
	if ok {
		settle(nil)
	}
	return ok
}

func TestOnlyARefusedLoginOrOneNeverAnsweredSpendsATry(t *testing.T) {
	clock := providertest.NewClock(time.Now())
	try := service.LoginTryForTest{UserID: "usr_ana", Server: "imap.mail.example", LoginUser: "ana@mail.example"}
	for name, c := range map[string]struct {
		err    error
		spends bool
	}{
		"a password the server took":           {nil, false},
		"IMAP turned off":                      {fmt.Errorf("%w: off", account.ErrIMAPOff), false},
		"a server not reached":                 {fmt.Errorf("%w: no route", account.ErrUnreachable), false},
		"an address already there":             {account.ErrDuplicate, false},
		"a host on a private network":          {account.ErrPrivateHost, false},
		"a refused login":                      {fmt.Errorf("%w: no", account.ErrLoginRefused), true},
		"a login sent and never answered":      {fmt.Errorf("%w: %w", account.ErrUnreachable, provider.ErrLoginUnanswered), true},
		"a check in the write that said no":    {errors.New("no longer theirs"), false},
		"a server too busy before the login":   {fmt.Errorf("%w: later", account.ErrUnreachable), false},
		"a login its server answered too late": {fmt.Errorf("add: %w", provider.ErrLoginUnanswered), true},
	} {
		l := service.NewLoginTriesForTest(clock.Now)
		for i := range service.RefusedPasswordsForTest {
			settle, wait, ok := l.Take(try)
			if !ok {
				t.Fatalf("%s: try %d waits %s", name, i+1, wait)
			}
			settle(c.err)
		}
		if got := allowed(l, try); got == c.spends {
			t.Errorf("%s, five times: a sixth is allowed %v, want %v", name, got, !c.spends)
		}
	}
}

func TestATryIsSpentFromEveryBucketItNamesOrFromNone(t *testing.T) {
	clock := providertest.NewClock(time.Now())
	l := service.NewLoginTriesForTest(clock.Now)
	guess := service.LoginTryForTest{UserID: "usr_ana", Server: "imap.mail.example", LoginUser: "bea@mail.example"}
	refusedTries(t, l, guess, service.RefusedPasswordsForTest)
	// Refused by that login's bucket, again and again, which costs the
	// person's nothing: five are left of it.
	for range 20 {
		if _, wait, ok := l.Take(guess); ok || wait <= 0 {
			t.Fatalf("a sixth guess at one login: allowed %v, wait %s", ok, wait)
		}
	}
	other := service.LoginTryForTest{UserID: "usr_ana", AccountID: "acc_1"}
	refusedTries(t, l, other, service.RefusedLoginsForTest-service.RefusedPasswordsForTest)
	if allowed(l, service.LoginTryForTest{UserID: "usr_ana"}) {
		t.Error("the person's bucket has more than its ten")
	}
	// Both of the last one's buckets are empty: the wait is the longer one's.
	_, wait, ok := l.Take(other)
	_, mailbox, _ := l.Take(service.LoginTryForTest{AccountID: "acc_1"})
	_, person, _ := l.Take(service.LoginTryForTest{UserID: "usr_ana"})
	if ok || wait != max(mailbox, person) || mailbox <= person {
		t.Errorf("the wait is %s, of %s for the mailbox and %s for the person", wait, mailbox, person)
	}
	if wait > time.Minute {
		t.Errorf("a wait of %s: more than a minute", wait)
	}
	clock.Advance(wait)
	if !allowed(l, other) {
		t.Error("once the wait it was told was over, it still waits")
	}
}

func TestOneLoginHasOneBucketHoweverItIsSpelt(t *testing.T) {
	clock := providertest.NewClock(time.Now())
	l := service.NewLoginTriesForTest(clock.Now)
	// Each guess by somebody else, as a person's own bucket would hide it.
	spelt := []service.LoginTryForTest{
		{Server: "imap.mail.example", LoginUser: "bea@mail.example"},
		{Server: "IMAP.Mail.Example", LoginUser: "bea@mail.example"},
		{Server: "imap.mail.example.", LoginUser: "Bea@Mail.Example"},
		{Server: " imap.mail.example ", LoginUser: " bea@mail.example "},
		{Server: "imap.mail.example", LoginUser: "BEA@MAIL.EXAMPLE"},
	}
	for i, try := range spelt {
		try.UserID = fmt.Sprintf("usr_%d", i)
		refusedTries(t, l, try, 1)
	}
	for _, try := range spelt {
		if allowed(l, try) {
			t.Errorf("a sixth guess, spelt %q at %q, is allowed", try.LoginUser, try.Server)
		}
	}
	for _, try := range []service.LoginTryForTest{
		{Server: "imap.other.example", LoginUser: "bea@mail.example"},
		{Server: "imap.mail.example", LoginUser: "bob@mail.example"},
		// A try with half of it names no login.
		{UserID: "usr_9", LoginUser: "bea@mail.example"}, {UserID: "usr_9", Server: "imap.mail.example"},
	} {
		if !allowed(l, try) {
			t.Errorf("%+v waits for a bucket that is not its own", try)
		}
	}
}

func TestAnAccountOfApplesHasOneBucketHoweverItsServerAndItsLoginAreSpelt(t *testing.T) {
	// Apple's server takes a name with any of its domains, or alone, and is
	// one server under each spelling of its name.
	clock := providertest.NewClock(time.Now())
	l := service.NewLoginTriesForTest(clock.Now)
	add := func(server, email, login string) account.AddRequest {
		return account.AddRequest{Provider: provider.KindIMAP, ICloud: server == "", Email: email, LoginUser: login, IMAPHost: server}
	}
	spelt := []account.AddRequest{
		add("", "ana@icloud.com", ""),
		add("imap.mail.me.com.", "ana@icloud.com", ""),
		add("IMAP.mail.me.com", "Ana@Me.com", ""),
		add("", "ana@family.example", "ana@mac.com"),
		add(" imap.mail.me.com. ", "ana@family.example", " ANA "),
	}
	asked := func(i int, req account.AddRequest) service.LoginTryForTest {
		// Each guess by somebody else, as a person's own bucket would hide it.
		return service.AddTryForTest(service.Principal{UserID: fmt.Sprintf("usr_%d", i)}, req)
	}
	for i, req := range spelt {
		refusedTries(t, l, asked(i, req), 1)
	}
	for i, req := range spelt {
		if allowed(l, asked(i, req)) {
			t.Errorf("a sixth guess, as %q or %q at %q, is allowed", req.LoginUser, req.Email, req.IMAPHost)
		}
	}
	for i, req := range []account.AddRequest{
		add("", "bob@icloud.com", ""), add("", "ana@family.example", ""), add("imap.mail.example", "ana@icloud.com", ""),
		add("imap.mail.example", "ana@icloud.com", "ana"),
	} {
		if !allowed(l, asked(i, req)) {
			t.Errorf("%q or %q at %q waits for a bucket that is not its own", req.LoginUser, req.Email, req.IMAPHost)
		}
	}
}

func TestATryThatNeverSettlesStaysSpent(t *testing.T) {
	clock := providertest.NewClock(time.Now())
	l := service.NewLoginTriesForTest(clock.Now)
	try := service.LoginTryForTest{AccountID: "acc_1"}
	for i := range service.RefusedPasswordsForTest {
		if _, _, ok := l.Take(try); !ok {
			t.Fatalf("try %d, beside the ones still running, waits", i+1)
		}
	}
	if _, _, ok := l.Take(try); ok {
		t.Error("a sixth password beside five logins still running is allowed")
	}
}
