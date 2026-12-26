package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/thehappieco/mailie/internal/account"
	"github.com/thehappieco/mailie/internal/auth"
	"github.com/thehappieco/mailie/internal/provider"
	"github.com/thehappieco/mailie/internal/workspace"
)

// Acts of a person an extension proved signed in elsewhere.
//
// An extension of the daemon may prove, by its own means, that a person of
// this server signed in at a moment, and that they ask for one act in one
// workspace: a mailbox added with its password, or a mailbox's new password.
// ActSignedIn is the way in. The proof stands in the place of a session and of
// its step-up, for that one act, and of nothing else: every other rule is the
// one a session's act runs under, through the unexported act a session's
// method calls too (addAccount, replacePassword), with the freshness hook, the
// link gate and the checks its write makes.
//
// It is not ActFor. A request ActFor carries is recorded and answered again
// for as long as its record is kept, never passes a step-up, and may come from
// somebody suspended; a proof is recent, serves one act, is recorded nowhere
// here, and stands for nobody suspended. Both build the same principal, a
// person acting through an extension (auth.KindPerson), so the proof is an
// argument of the acts that take one and is never read from the principal: an
// act that was handed none refuses such a person (requireStanding), as every
// exported method that takes a principal does.
//
// What ends a session cannot end a proof, so a proof is compared, before the
// act's slow part and again inside its write, with what ended the person's
// sessions here (auth.Users.RequireSignIn), and it must be recent. A
// membership an external directory ended but whose end is not confirmed yet
// (workspace.HeldTx) is refused for now rather than for good.
//
// An act that answers nil has committed, whatever its context or anything
// that follows a commit did; one that answers an error wrote nothing. No
// transport reaches any of it: it is called from Go, by an extension.

// SignedIn is a person an extension proved signed in elsewhere, for one act.
type SignedIn struct {
	// UserID is the person, and WorkspaceID the workspace the act is for:
	// both always, and never the operator's workspace.
	UserID, WorkspaceID string
	// At is when they last proved who they are, in whole seconds.
	At time.Time
	// Beside makes what the extension keeps of a mailbox this act adds,
	// written in the transaction that creates it; nil keeps nothing.
	Beside account.Beside
}

// signedInProof is a SignedIn as one act carries it. The inner acts take it
// beside the principal, nil for a session and a key.
type signedInProof struct {
	SignedIn
	// started is set right before the registry is called, which reads and
	// then asks a mail server: from then on no refusal says that nothing was
	// begun.
	started bool
}

// provesFor reports whether the proof is p's own: a person acting through an
// extension, and the one it was made for. A nil proof is nobody's.
func (pr *signedInProof) provesFor(p Principal) bool {
	return pr != nil && p.IsDelegated() && p.UserID != "" && pr.UserID == p.UserID
}

// begin records that the act is about to ask outside this server; nothing for
// a session or a key, whose answers never say it.
func (pr *signedInProof) begin() {
	if pr != nil {
		pr.started = true
	}
}

// standing is what an act asks of whoever runs it beyond their rights: that
// they proved who they are, recently.
type standing struct {
	// stepUp says the act asks a session for a fresh step-up. A person signed
	// in elsewhere, who has none, proves a recent sign-in whether or not a
	// session is asked anything.
	stepUp bool
	// within is how old a sign-in made elsewhere may be, and margin how long
	// the act may still take before its write asks again, where no margin is
	// left to give.
	within, margin time.Duration
}

// signInMargin is what is asked of a sign-in made elsewhere before an act's
// slow part: still recent once a login is over and what it proved is written
// (account.FinishTimeout, which bounds the same two for a grant), with five
// seconds of slack. Without it the act would spend a login at somebody's mail
// server for a write bound to refuse it.
const signInMargin = account.FinishTimeout + 5*time.Second

var (
	// linkStanding is what adding a mailbox asks.
	linkStanding = standing{stepUp: true, within: auth.StepUpWindow, margin: signInMargin}
	// passwordStanding is what a mailbox's new password asks: nothing more of
	// a session, as authorizing a mailbox again asks nothing more.
	passwordStanding = standing{within: auth.StepUpWindow, margin: signInMargin}
)

// Causes a refusal of these acts carries, beside the ones the package has.
var (
	// ErrInvalidValue is a value somebody typed that the act's rules refuse.
	ErrInvalidValue = errors.New("service: a value was refused")
	// ErrNoAccountKey is a person who has no account key yet, to whom nothing
	// is sealed and who could write no mailbox its key.
	ErrNoAccountKey = errors.New("service: the person has no account key")
	// ErrMembershipHeld is a membership of the workspace that is held
	// (workspace.HeldTx): refused for now, never as somebody who left.
	ErrMembershipHeld = errors.New("service: the membership is held until the directory confirms how it stands")
)

var errMembershipHeld = E(CodeConflict, "whether you are still a member of this workspace is not confirmed yet; "+
	"nothing was changed", ErrMembershipHeld)

// gateRefusal is the link gate's own refusal of a person signed in elsewhere,
// told from every refusal of this server's: only whoever set the gate knows
// what it means.
type gateRefusal struct{ err error }

func (g *gateRefusal) Error() string { return g.err.Error() }
func (g *gateRefusal) Unwrap() error { return g.err }

// ofGate marks the gate's own refusal, for a proof alone: a session is
// answered what the gate said, as it is.
func (pr *signedInProof) ofGate(err error) error {
	var se *Error
	if pr == nil || !errors.As(err, &se) || errors.Is(err, ErrLinkGateUnasked) {
		return err
	}
	return &gateRefusal{err: err}
}

// ofValue gives a bad_request found in what a person signed in elsewhere
// typed the cause that says so (ErrInvalidValue); any other error, and every
// error of a session's or a key's, is left as it is. A text that is not the
// current one is a bad_request too, with a cause and a word of its own.
func (pr *signedInProof) ofValue(err error) error {
	if pr == nil || err == nil || CodeOf(err) != CodeBadRequest || errors.Is(err, ErrNotCurrentText) {
		return err
	}
	return fmt.Errorf("%w: %w", ErrInvalidValue, err)
}

// personPrincipal is u as somebody acting through an extension, with no
// session and no key: what ActFor and ActSignedIn alone make.
func personPrincipal(u auth.User) Principal {
	return Principal{Kind: auth.KindPerson, UserID: u.ID, UserRole: u.Role, Scope: auth.ScopeAdmin}
}

// requireStanding refuses a caller who has not proved who they are recently
// enough for an act, before anything slow; the act's write asks again
// (standingTx), which is the answer that counts. A session is asked for its
// step-up where the act needs one, and a key for nothing. A person signed in
// elsewhere is asked by their proof, never by their kind: without one, or
// with somebody else's, they are refused, and so is whoever a new kind of
// principal would be.
func (s *Service) requireStanding(ctx context.Context, p Principal, proof *signedInProof, need standing) error {
	switch {
	case proof.provesFor(p):
		return s.requireSignedIn(ctx, proof.SignedIn, need)
	case proof != nil:
		return errNeedsOwnSession
	case p.IsSession():
		if !need.stepUp {
			return nil
		}
		return s.requireStepUp(ctx, p)
	case p.IsKey():
		return nil
	default:
		return errNeedsOwnSession
	}
}

// standingTx is requireStanding inside the act's write: with no margin, since
// nothing slow is left.
func (s *Service) standingTx(ctx context.Context, tx *sql.Tx, p Principal, proof *signedInProof, need standing) error {
	switch {
	case proof.provesFor(p):
		return s.signedInTx(ctx, tx, proof.SignedIn, need.within)
	case proof != nil:
		return errNeedsOwnSession
	case p.IsSession():
		if !need.stepUp {
			return nil
		}
		return s.stepUpTx(ctx, tx, p)
	case p.IsKey():
		return nil
	default:
		return errNeedsOwnSession
	}
}

// requireSignedIn asks of a sign-in made elsewhere whether it still stands and
// will once the act's slow part is over, and then that the person's
// membership of the workspace is not held.
func (s *Service) requireSignedIn(ctx context.Context, in SignedIn, need standing) error {
	if err := s.users.RequireSignIn(ctx, in.UserID, in.At, need.within, need.margin); err != nil {
		return fromSignIn(err)
	}
	return s.precheck(ctx, func(tx *sql.Tx) error { return notHeldTx(ctx, tx, in) })
}

// signedInTx is requireSignedIn inside a transaction. within 0 is a sign-in
// of any age.
func (s *Service) signedInTx(ctx context.Context, tx *sql.Tx, in SignedIn, within time.Duration) error {
	if err := s.users.RequireSignInTx(ctx, tx, in.UserID, in.At, within); err != nil {
		return fromSignIn(err)
	}
	return notHeldTx(ctx, tx, in)
}

// notHeldTx refuses, for now, a person whose membership of the workspace is
// held. A held membership is disabled, so every check after this one would
// answer as for somebody who left.
func notHeldTx(ctx context.Context, tx *sql.Tx, in SignedIn) error {
	held, err := workspace.HeldTx(ctx, tx, in.WorkspaceID, in.UserID)
	switch {
	case err != nil:
		return E(CodeInternal, "reading the membership failed", err)
	case held:
		return errMembershipHeld
	}
	return nil
}

// fromSignIn renders a sign-in made elsewhere that no longer stands, keeping
// why as its cause.
func fromSignIn(err error) error {
	switch {
	case errors.Is(err, auth.ErrSignInOld):
		return E(CodeNotAuthorized, "this needs a more recent sign-in: sign in again", err)
	case errors.Is(err, auth.ErrUserNotFound), errors.Is(err, auth.ErrUserDisabled):
		return E(CodeNotAuthorized, errActorInactive.Message, err)
	}
	return E(CodeInternal, "reading how the sign-in stands failed", err)
}

// activeMemberTx reads a person's membership of a workspace inside a
// transaction. One that is not active, or never was, is a workspace that does
// not exist for them.
func activeMemberTx(ctx context.Context, tx *sql.Tx, workspaceID, userID string) (workspace.Member, error) {
	m, err := workspace.MemberTx(ctx, tx, workspaceID, userID)
	switch {
	case errors.Is(err, workspace.ErrNotMember):
		return workspace.Member{}, errNoWorkspace
	case err != nil:
		return workspace.Member{}, err
	case !m.Active():
		return workspace.Member{}, errNoWorkspace
	}
	return m, nil
}

// workspaceOpen asks of a workspace, where a mailbox of it was not found, that
// p is an active member (not found otherwise) and that it is used now: a
// withheld team is not_authorized and a closed one a conflict, whose mailboxes
// are otherwise not found to anybody. It speaks of the workspace alone.
func (s *Service) workspaceOpen(ctx context.Context, p Principal, workspaceID string) error {
	if s.workspaces == nil {
		return errNoWorkspace
	}
	err := s.precheck(ctx, func(tx *sql.Tx) error {
		if _, err := activeMemberTx(ctx, tx, workspaceID, p.UserID); err != nil {
			return err
		}
		return s.openTx(ctx, tx, workspaceID)
	})
	if err != nil {
		return fromWorkspace(err, "reading the workspace failed")
	}
	return nil
}

// SignedInActs are what an extension may run for a person it proved signed in
// elsewhere (ActSignedIn): one act, once, whatever comes of it. A second call
// is refused before anything of it is read, as an act with no proof is; the
// next act takes a proof of its own.
type SignedInActs struct {
	s  *Service
	in SignedIn
	// p is the person, acting through the extension.
	p Principal
	// spent is set by the one act the proof serves.
	spent atomic.Bool
}

var errProofSpent = E(CodeNotAuthorized, "a sign-in proved elsewhere is good for one act, and this one was used",
	ErrNeedsOwnSession)

// take is the proof for the act that asks first, and none after it.
func (a *SignedInActs) take() (*signedInProof, error) {
	if !a.spent.CompareAndSwap(false, true) {
		return nil, errProofSpent
	}
	return &signedInProof{SignedIn: a.in}, nil
}

// ActSignedIn returns what an extension may run for in's person. The person
// must be here and active, and neither disabled nor suspended, and the proof
// must name a workspace that people are members of; everything else is each
// act's to ask. Its error is a *SignedInRefused.
func (s *Service) ActSignedIn(ctx context.Context, in SignedIn) (*SignedInActs, error) {
	p, err := s.signedInPerson(ctx, in)
	if err != nil {
		return nil, refuseSignedIn(ctx, err, false)
	}
	return &SignedInActs{s: s, in: in, p: p}, nil
}

func (s *Service) signedInPerson(ctx context.Context, in SignedIn) (Principal, error) {
	if s.store == nil || s.users == nil || s.accounts == nil {
		return Principal{}, E(CodeInternal, "this service has no database to run an act in", nil)
	}
	if in.UserID == "" {
		return Principal{}, errActorInactive
	}
	u, err := s.users.Get(ctx, in.UserID)
	switch {
	case errors.Is(err, auth.ErrUserNotFound):
		return Principal{}, errActorInactive
	case err != nil:
		return Principal{}, E(CodeInternal, "reading the person failed", err)
	case u.Disabled:
		// Suspended too.
		return Principal{}, errActorInactive
	case in.WorkspaceID == "", in.WorkspaceID == workspace.OperatorID:
		// Nobody is a member of the operator's.
		return Principal{}, errNoWorkspace
	case in.At.IsZero():
		return Principal{}, fromSignIn(auth.ErrSignInOld)
	}
	return personPrincipal(u), nil
}

// SignedInStands reports whether in's person may still be told how an act of
// theirs went: their sign-in, of any age, is after everything that ended
// their sessions, they are active, and their membership of the workspace is
// active and not held, all as an act's write asks it. A team closed or
// withheld meanwhile ends nothing. An error is a read that failed, never an
// answer.
func (s *Service) SignedInStands(ctx context.Context, in SignedIn) (bool, error) {
	if s.store == nil || s.users == nil {
		return false, E(CodeInternal, "this service has no database to read a sign-in in", nil)
	}
	err := s.precheck(ctx, func(tx *sql.Tx) error {
		if err := s.signedInTx(ctx, tx, in, 0); err != nil {
			return err
		}
		_, err := activeMemberTx(ctx, tx, in.WorkspaceID, in.UserID)
		return err
	})
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, auth.ErrSignInOld), errors.Is(err, auth.ErrUserNotFound), errors.Is(err, auth.ErrUserDisabled),
		errors.Is(err, ErrMembershipHeld), errors.Is(err, errNoWorkspace):
		return false, nil
	}
	return false, E(CodeInternal, "reading how the sign-in stands failed", err)
}

// MailServers are the mail servers a form named, each of them: a mailbox on
// any server but a provider's own.
type MailServers struct {
	IMAPHost string
	IMAPPort int
	SMTPHost string
	SMTPPort int
	// SMTPTLS is implicit or starttls.
	SMTPTLS string
}

// SignedInAdd is a mailbox with its password, as a person typed it. It is
// never logged, and no error quotes it.
type SignedInAdd struct {
	// Provider is icloud or imap, never guessed from the address.
	Provider, Email, Password, DisplayName string
	// Servers is nil when the form named none: imap needs them, and icloud
	// has Apple's alone.
	Servers *MailServers
	// LoginUser is who logs in when it is not the address, and
	// SyncConsentVersion the revision of the sync text agreed to on a team's
	// behalf. Nil is a form that said nothing.
	LoginUser, SyncConsentVersion *string
}

// SignedInDone is what an act that committed did: the mailbox, and its
// workspace.
type SignedInDone struct{ AccountID, WorkspaceID string }

// neverCurrent is a revision of a text that is never the current one, and
// that no trimming leaves empty: what a revision that was sent, but is empty
// or has white space around it, is asked as. linkInto trims a revision, and
// reads an empty one as none.
const neverCurrent = "\x00"

// Add adds a password mailbox to the workspace, as AddAccount does for a
// person signed in, under the same rules and with the same consequences, but
// that it has no key: a key is sealed by a browser that holds the person's
// account key, and theirs is elsewhere. It starts without one, read by the
// flag alone, and somebody who reads it writes its first key later
// (docs/key-scheme.md section 12.14); the person must have an account key all
// the same, so that there is somebody who can.
//
// Everything that needs no mail server is asked first, so that nothing wrong
// ever reaches one: the values, the sign-in, who may link there, the text
// agreed to, the freshness hook for a team, the account key, the link gate,
// and how many logins were refused lately.
//
// Its error is a *SignedInRefused, and then nothing was written.
func (a *SignedInActs) Add(ctx context.Context, req SignedInAdd) (SignedInDone, error) {
	proof, err := a.take()
	if err != nil {
		return SignedInDone{}, refuseSignedIn(ctx, err, false)
	}
	add, err := signedInAddRequest(a.in, req)
	if err != nil {
		return SignedInDone{}, refuseSignedIn(ctx, proof.ofValue(err), false)
	}
	created, _, err := a.s.addAccount(ctx, a.p, add, proof)
	if err != nil {
		return SignedInDone{}, refuseSignedIn(ctx, err, proof.started)
	}
	return SignedInDone{AccountID: created.ID, WorkspaceID: created.WorkspaceID}, nil
}

// ReplacePassword gives a password mailbox of the workspace its new password,
// as the exported method of that name does for a person signed in, whoever
// manages it. A closed team, whose mailboxes are not found to anybody, is said
// to be closed to its members.
//
// Its error is a *SignedInRefused, and then nothing was written.
func (a *SignedInActs) ReplacePassword(ctx context.Context, accountID, password string) (SignedInDone, error) {
	proof, err := a.take()
	if err != nil {
		return SignedInDone{}, refuseSignedIn(ctx, err, false)
	}
	if err := checkNewPassword(password); err != nil {
		return SignedInDone{}, refuseSignedIn(ctx, proof.ofValue(err), false)
	}
	replaced, err := a.s.replacePassword(ctx, a.p, accountID, ReplacePasswordRequest{Password: password}, proof)
	if err != nil {
		return SignedInDone{}, refuseSignedIn(ctx, err, proof.started)
	}
	return SignedInDone{AccountID: replaced.ID, WorkspaceID: replaced.WorkspaceID}, nil
}

// The bounds of what a person signed in elsewhere types, in characters. A
// session's form says less of a mailbox than this one must: there it is the
// account's own page, whose requests are bounded and whose empty fields mean
// a default.
const (
	minTypedAddress = 3
	maxTypedAddress = 320
	maxTypedHost    = 253
	maxPort         = 65535
)

var (
	errTypedProvider = E(CodeBadRequest, "provider must be icloud or imap", nil)
	errTypedAddress  = Ef(CodeBadRequest, nil, "an address has %d to %d characters", minTypedAddress, maxTypedAddress)
	errTypedLogin    = Ef(CodeBadRequest, nil, "a login name has 1 to %d characters", maxTypedAddress)
	errTypedNoServer = E(CodeBadRequest, "name both mail servers, their ports and the TLS mode", nil)
	errTypedServer   = E(CodeBadRequest, "an iCloud account always uses Apple's servers; name none", nil)
	errTypedHost     = Ef(CodeBadRequest, nil, "a mail server's name has 1 to %d characters", maxTypedHost)
	errTypedPort     = Ef(CodeBadRequest, nil, "a port is 1 to %d", maxPort)
	errTypedTLS      = E(CodeBadRequest, "the TLS mode must be implicit or starttls", nil)
)

// signedInAddRequest is what a person signed in elsewhere typed, as the
// request addAccount takes, once it holds what that request leaves to a
// default or never bounds: a provider that is named, a password (an empty one
// would start a consent), whole servers or none, and a revision that is not
// read as absent.
func signedInAddRequest(in SignedIn, req SignedInAdd) (AddAccountRequest, error) {
	if req.Provider != account.ICloud && req.Provider != string(provider.KindIMAP) {
		return AddAccountRequest{}, errTypedProvider
	}
	if err := checkNewPassword(req.Password); err != nil {
		return AddAccountRequest{}, err
	}
	if !charactersIn(req.Email, minTypedAddress, maxTypedAddress) {
		return AddAccountRequest{}, errTypedAddress
	}
	add := AddAccountRequest{
		Email: req.Email, Password: req.Password, Provider: req.Provider, DisplayName: req.DisplayName,
		WorkspaceID: in.WorkspaceID,
	}
	if req.LoginUser != nil {
		if !charactersIn(*req.LoginUser, 1, maxTypedAddress) || strings.TrimSpace(*req.LoginUser) == "" {
			return AddAccountRequest{}, errTypedLogin
		}
		add.LoginUser = *req.LoginUser
	}
	switch {
	case req.Provider == account.ICloud && req.Servers != nil:
		return AddAccountRequest{}, errTypedServer
	case req.Provider == string(provider.KindIMAP) && req.Servers == nil:
		return AddAccountRequest{}, errTypedNoServer
	case req.Servers != nil:
		if err := req.Servers.check(); err != nil {
			return AddAccountRequest{}, err
		}
		add.IMAPHost, add.IMAPPort = req.Servers.IMAPHost, req.Servers.IMAPPort
		add.SMTPHost, add.SMTPPort, add.SMTPTLS = req.Servers.SMTPHost, req.Servers.SMTPPort, req.Servers.SMTPTLS
	}
	if req.SyncConsentVersion != nil {
		add.SyncConsentVersion = *req.SyncConsentVersion
		if add.SyncConsentVersion == "" || strings.TrimSpace(add.SyncConsentVersion) != add.SyncConsentVersion {
			add.SyncConsentVersion = neverCurrent
		}
	}
	return add, nil
}

func (m *MailServers) check() error {
	for _, host := range []string{m.IMAPHost, m.SMTPHost} {
		if !charactersIn(host, 1, maxTypedHost) {
			return errTypedHost
		}
	}
	for _, port := range []int{m.IMAPPort, m.SMTPPort} {
		if port < 1 || port > maxPort {
			return errTypedPort
		}
	}
	if m.SMTPTLS != "implicit" && m.SMTPTLS != "starttls" {
		return errTypedTLS
	}
	return nil
}

func charactersIn(s string, least, most int) bool {
	n := utf8.RuneCountInString(s)
	return n >= least && n <= most
}

// SignedInRefusal is why an act of a person signed in elsewhere was refused,
// from a closed list of its own: never one of Refusals, which an extension
// that carries requests maps one by one, and never read by RefusalOf, whose
// answer for a cause it does not know is the code's.
type SignedInRefusal string

// The refusals.
const (
	// SignedInLoginRefused: the mail server refused the address or the
	// password, or says that IMAP is turned off for the account.
	SignedInLoginRefused SignedInRefusal = "login_refused"
	// SignedInConnectFailed: the mail server could not be reached, or did not
	// answer as one that takes a login.
	SignedInConnectFailed SignedInRefusal = "connect_failed"
	// SignedInInvalidValue: a value the act's rules refuse.
	SignedInInvalidValue SignedInRefusal = "invalid_value"
	// SignedInAlreadyAdded: the workspace holds the address, live or removed
	// and kept, which are never told apart.
	SignedInAlreadyAdded SignedInRefusal = "already_added"
	// SignedInNotCurrentText: not the revision of the text accepted now.
	SignedInNotCurrentText SignedInRefusal = "not_current_text"
	// SignedInNoAccountKey: the person has no account key yet.
	SignedInNoAccountKey SignedInRefusal = "no_account_key"
	// SignedInStateChanged: the mailbox or the person's place is not what the
	// act was asked on: a mailbox that signs in with its provider, a
	// membership held once the act had begun.
	SignedInStateChanged SignedInRefusal = "state_changed"
	// SignedInRateLimited: mail servers refused too many logins lately, or
	// never answered them; the server was asked nothing.
	SignedInRateLimited SignedInRefusal = "rate_limited"
	// SignedInMembershipsUnconfirmed: whether they may could not be confirmed
	// now.
	SignedInMembershipsUnconfirmed SignedInRefusal = "memberships_unconfirmed"
	// SignedInReauthRequired: the sign-in is too old, or not after what ended
	// the person's sessions.
	SignedInReauthRequired SignedInRefusal = "reauth_required"
	// SignedInAccountInactive: nobody here, or somebody disabled or
	// suspended.
	SignedInAccountInactive SignedInRefusal = "account_inactive"
	// SignedInNotAuthorized: their place in the workspace does not allow it.
	SignedInNotAuthorized SignedInRefusal = "not_authorized"
	// SignedInNotFound: no such workspace or mailbox, for them.
	SignedInNotFound SignedInRefusal = "not_found"
	// SignedInTeamClosed: the team is closed.
	SignedInTeamClosed SignedInRefusal = "team_closed"
	// SignedInTeamWithheld: teams are not offered here.
	SignedInTeamWithheld SignedInRefusal = "team_withheld"
	// SignedInTryAgain: a fault of this server's before it began anything.
	SignedInTryAgain SignedInRefusal = "try_again"
	// SignedInAppFailed: a fault of this server's once it had begun.
	SignedInAppFailed SignedInRefusal = "app_failed"
	// SignedInGate: the link gate refused the link itself. What it means is
	// in the cause, for whoever set the gate.
	SignedInGate SignedInRefusal = "gate"
	// SignedInInterrupted: the act's own context ended before it wrote. What
	// it means is for whoever ended it (context.Cause).
	SignedInInterrupted SignedInRefusal = "interrupted"
)

// SignedInRefusals lists every refusal, in a fixed order.
func SignedInRefusals() []SignedInRefusal {
	return []SignedInRefusal{
		SignedInLoginRefused, SignedInConnectFailed, SignedInInvalidValue, SignedInAlreadyAdded,
		SignedInNotCurrentText, SignedInNoAccountKey, SignedInStateChanged, SignedInRateLimited,
		SignedInMembershipsUnconfirmed, SignedInReauthRequired, SignedInAccountInactive, SignedInNotAuthorized,
		SignedInNotFound, SignedInTeamClosed, SignedInTeamWithheld, SignedInTryAgain, SignedInAppFailed,
		SignedInGate, SignedInInterrupted,
	}
}

// SignedInRefused is every error of ActSignedIn and of the acts it returns.
type SignedInRefused struct {
	Word SignedInRefusal
	// Started says the act had begun, and may have asked a mail server
	// something, when it ended. A refusal that says it may be asked again as
	// it is never carries it, but reauth_required.
	Started bool
	// Retry is how long to wait before asking again, 0 when nothing says.
	Retry time.Duration
	// Err is the cause, for errors.Is and errors.As. It is never printed: it
	// can name an address or a mail server that somebody typed.
	Err error
}

// Error says the word, and nothing else.
func (e *SignedInRefused) Error() string { return "service: refused: " + string(e.Word) }

func (e *SignedInRefused) Unwrap() error { return e.Err }

// signedInCauses is what each refusal is read from: the first whose sentinel
// the error carries. What wraps an error of somebody else's (the hooks', what
// somebody typed) comes first, so that nothing inside it is read instead.
var signedInCauses = []struct {
	err  error
	word SignedInRefusal
}{
	{ErrFreshUnconfirmed, SignedInMembershipsUnconfirmed},
	{ErrLinkGateUnasked, SignedInMembershipsUnconfirmed},
	{ErrMembershipHeld, SignedInMembershipsUnconfirmed},
	{ErrInvalidValue, SignedInInvalidValue},
	{account.ErrPrivateHost, SignedInInvalidValue},
	{account.ErrLoginRefused, SignedInLoginRefused},
	{account.ErrIMAPOff, SignedInLoginRefused},
	{account.ErrUnreachable, SignedInConnectFailed},
	{account.ErrDuplicate, SignedInAlreadyAdded},
	{account.ErrRemovedDuplicate, SignedInAlreadyAdded},
	{ErrNotCurrentText, SignedInNotCurrentText},
	{ErrNoAccountKey, SignedInNoAccountKey},
	{account.ErrNotPassword, SignedInStateChanged},
	{account.ErrNotOAuth, SignedInStateChanged},
	{auth.ErrSignInOld, SignedInReauthRequired},
	{ErrActorInactive, SignedInAccountInactive},
	{account.ErrOwnerInactive, SignedInAccountInactive},
	{account.ErrUnknownOwner, SignedInAccountInactive},
	{auth.ErrUserDisabled, SignedInAccountInactive},
	{auth.ErrUserNotFound, SignedInAccountInactive},
	{ErrTeamClosed, SignedInTeamClosed},
	{workspace.ErrClosed, SignedInTeamClosed},
	{ErrTeamWithheld, SignedInTeamWithheld},
}

// refuseSignedIn is err as the refusal of an act of a person signed in
// elsewhere, never nil. ctx is the act's own, and started whether it had
// begun: nothing it wrote is there, but it may have asked a mail server, so
// from then on a refusal that says "ask again as it is" is one that says it
// did not work.
func refuseSignedIn(ctx context.Context, err error, started bool) *SignedInRefused {
	out := &SignedInRefused{Word: signedInWord(ctx, err), Started: started, Err: err}
	if started {
		switch out.Word {
		case SignedInMembershipsUnconfirmed:
			out.Word = SignedInStateChanged
		case SignedInTryAgain, SignedInRateLimited:
			out.Word = SignedInAppFailed
		}
	}
	switch out.Word {
	case SignedInRateLimited, SignedInMembershipsUnconfirmed, SignedInTryAgain, SignedInGate:
		out.Retry = RetryAfterOf(err)
	}
	return out
}

func signedInWord(ctx context.Context, err error) SignedInRefusal {
	if ctx.Err() != nil {
		// Whatever the error says: a login cut short comes back as a server
		// that could not be reached. The login's own time is another context,
		// so a slow server is still one.
		return SignedInInterrupted
	}
	var gate *gateRefusal
	if errors.As(err, &gate) {
		return SignedInGate
	}
	for _, c := range signedInCauses {
		if errors.Is(err, c.err) {
			return c.word
		}
	}
	switch CodeOf(err) {
	case CodeRateLimited:
		return SignedInRateLimited
	case CodeNotAuthorized, CodeUnauthorized:
		return SignedInNotAuthorized
	case CodeNotFound:
		return SignedInNotFound
	}
	return SignedInTryAgain
}
