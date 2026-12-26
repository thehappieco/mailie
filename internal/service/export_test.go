package service

import (
	"context"
	"errors"
	"time"

	"github.com/thehappieco/mailie/internal/account"
	"github.com/thehappieco/mailie/internal/provider"
	"github.com/thehappieco/mailie/internal/store"
)

// SetSendRetryForTest sets how long a send waits before each new attempt
// when the server says to try later: tests cannot wait the real 55 s.
func SetSendRetryForTest(s *Service, waits ...time.Duration) { s.sendRetry = waits }

// SetReadBackForTest sets how long each step of reading a mailbox back after
// its write may take: a test that holds the reads would wait it out.
func SetReadBackForTest(s *Service, d time.Duration) { s.readBack = d }

// SignInExternalMeanwhileForTest is SignInExternal with meanwhile run
// between the write that applies an existing person's document and the
// sign-in's own: what a test needs to reach that moment.
func SignInExternalMeanwhileForTest(ctx context.Context, s *Service, in ExternalSignIn, meanwhile func()) (ExternalSignedIn, error) {
	return s.signInExternal(ctx, in, meanwhile)
}

// LinkErrorForTest is what a link at the provider's start or return answers
// for err, as the registry returned it.
func LinkErrorForTest(err error) error { return fromLink(err) }

// RunForTest runs do as one act of acts' request (PersonActs.run), with the
// request its write records: what a test needs to reach the moment after a
// commit.
func RunForTest(ctx context.Context, acts *PersonActs, act, accountID string,
	do func(req *store.Request) (store.RequestOutcome, error),
) (ActOutcome, error) {
	return acts.run(ctx, act, accountID, false, do)
}

// RenamedLabelMeanwhileForTest is PersonActs.RenamedLabel with meanwhile
// run between the check of the request's item and the rename's
// authorization: what a test needs to reach that moment.
func RenamedLabelMeanwhileForTest(ctx context.Context, acts *PersonActs, accountID, name string, meanwhile func()) (string, error) {
	return acts.renamedLabel(ctx, accountID, name, meanwhile)
}

// KeySidesForTest calls, as p, every branch of a use case whose other side
// is a key's or a session's own: a sealed grant given, a link's key, a
// send's owner, a consent's flows, and the guard of what needs a session; and
// both acts a person signed in elsewhere may run, with nobody's proof.
func KeySidesForTest(ctx context.Context, s *Service, p Principal, accountID, userID string) map[string]error {
	read := true
	_, _, grant := s.setAccess(ctx, p, accountID, userID, GrantRequest{Read: &read, Act: new(bool), Send: new(bool),
		Manage: new(bool), Grant: "sealed", PublicKey: "key"}, nil)
	add := AddAccountRequest{Email: "box@mail.example", Provider: "imap", Password: "secret",
		IMAPHost: "imap.mail.example", SMTPHost: "smtp.mail.example"}
	_, _, link := linkKeyFor(p, nil, add)
	_, _, added := s.addAccount(ctx, p, add, nil)
	_, replaced := s.replacePassword(ctx, p, accountID, ReplacePasswordRequest{Password: "secret"}, nil)
	out := map[string]error{"a sealed grant": grant, "a link's key": link, "a session's guard": requireSession(p),
		"an add with no proof": added, "a new password with no proof": replaced}
	if ownsSend(p, p.UserID, p.Actor()) {
		out["a send's owner"] = errors.New("owns a send")
	}
	if flows := s.flowsFor(p, provider.KindGmail); len(flows) > 0 {
		out["a consent's flows"] = errors.New("starts a consent")
	}
	return out
}

// LoginTryForTest is one login about to be tried (loginTry).
type LoginTryForTest struct{ AccountID, UserID, Server, LoginUser string }

// LoginTriesForTest are the buckets of refused logins, alone.
type LoginTriesForTest struct{ l *loginTries }

// NewLoginTriesForTest makes them, on now's clock.
func NewLoginTriesForTest(now func() time.Time) LoginTriesForTest {
	return LoginTriesForTest{l: newLoginTries(now)}
}

// Take is loginTries.take.
func (l LoginTriesForTest) Take(t LoginTryForTest) (settle func(error), wait time.Duration, ok bool) {
	return l.l.take(loginTry{accountID: t.AccountID, userID: t.UserID, server: t.Server, loginUser: t.LoginUser})
}

// AddTryForTest is the login an add by p is about to try (addTry).
func AddTryForTest(p Principal, add account.AddRequest) LoginTryForTest {
	try := addTry(p, add)
	return LoginTryForTest{AccountID: try.accountID, UserID: try.userID, Server: try.server, LoginUser: try.loginUser}
}

// RefusedLoginsForTest is how many logins servers may refuse one person at
// once, and RefusedPasswordsForTest one mailbox, or one login at one server.
const (
	RefusedLoginsForTest    = refusedLogins
	RefusedPasswordsForTest = refusedPasswords
)

// SomebodyElsesProofForTest calls, as p, both acts that take a proof, with
// one that is not p's.
func SomebodyElsesProofForTest(ctx context.Context, s *Service, p Principal, in SignedIn, accountID string) map[string]error {
	proof := &signedInProof{SignedIn: in}
	_, _, added := s.addAccount(ctx, p, AddAccountRequest{Email: "box@mail.example", Provider: "imap", Password: "secret",
		IMAPHost: "imap.mail.example", SMTPHost: "smtp.mail.example"}, proof)
	_, replaced := s.replacePassword(ctx, p, accountID, ReplacePasswordRequest{Password: "secret"}, proof)
	return map[string]error{"an add": added, "a new password": replaced}
}

// SignedInRefusalForTest is the refusal an act answers for err.
func SignedInRefusalForTest(ctx context.Context, err error, started bool) *SignedInRefused {
	return refuseSignedIn(ctx, err, started)
}

// SignedInCausesForTest lists the causes a refusal is read from, with the
// word each gives, in the order they are asked.
func SignedInCausesForTest() (causes []error, words []SignedInRefusal) {
	for _, c := range signedInCauses {
		causes, words = append(causes, c.err), append(words, c.word)
	}
	return causes, words
}
