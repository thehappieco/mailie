package service

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"log/slog"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/thehappieco/mailie/internal/account"
	"github.com/thehappieco/mailie/internal/auth"
	"github.com/thehappieco/mailie/internal/config"
	"github.com/thehappieco/mailie/internal/events"
	"github.com/thehappieco/mailie/internal/provider"
	"github.com/thehappieco/mailie/internal/store"
	"github.com/thehappieco/mailie/internal/workspace"
)

// Service is the use-case layer.
//
// A concrete struct, not an interface. There is one implementation and there
// will be one implementation; an interface here would buy nothing except a
// second place to keep the method set in step, and would push the transports
// towards testing against a fake service — which is exactly how REST and MCP
// drift apart. They are tested against this, wired to a temporary database and
// a fake mailbox.
type Service struct {
	accounts   *account.Registry
	keys       *auth.Keys
	users      *auth.Users
	workspaces *workspace.Repository
	store      *store.Store
	bus        *events.Bus
	sync       SyncController
	log        *slog.Logger
	now        func() time.Time

	// accessEpoch counts the commits that may have given or taken read
	// access to a mailbox from somebody: a grant set or revoked, a
	// membership disabled or removed, a mailbox linked or removed, a person
	// disabled or deleted. One daemon writes the database, so a counter in
	// memory sees every one; an event subscription reads again what its
	// caller may read whenever it moved (access.go).
	accessEpoch atomic.Int64
	// accessMu guards accessCh, closed and forgotten at every accessChanged:
	// what an open stream or download waits on to check again at once.
	accessMu sync.Mutex
	accessCh chan struct{}
	// noticeEpoch counts the commits that may have given somebody a notice
	// (notices.go): a mailbox removed, a team mailbox's sync turned off. An
	// event stream reads again whether its person has a new one only when
	// it moved.
	noticeEpoch atomic.Int64

	// searches has each caller search for text once at a time (messages.go).
	searches turns

	// publicURL is the console's origin: the base of every invite link.
	publicURL string
	// localConsole is whether a browser using the console runs on this
	// machine, which is the only place a loopback OAuth listener can be
	// reached from.
	localConsole bool
	// downloads bounds what originals and attachments hold in the spool.
	downloads *downloadBudget

	// spoolDir is where a send's attachments are held while it runs.
	spoolDir string
	// sendSpool bounds what sends in flight hold there.
	sendSpool *downloadBudget
	// sendRetry is how long to wait before each new attempt at a send the
	// server said to try later.
	sendRetry []time.Duration
	// readBack is readBackTimeout, shorter only in the package's tests.
	readBack time.Duration
	// pacer keeps each account under its provider's submission rate.
	pacer *sendPacer
	// logins bounds the logins mail servers refuse with a password somebody
	// typed: a new password's and an add's (logintries.go).
	logins *loginTries
	// sendHashKey keys the hash that identifies a message to its send
	// record (composeHash).
	sendHashKey []byte
	// consent names the revisions of the texts a person agrees to, every
	// one set.
	consent config.ConsentVersions
	// keysMayNotSend refuses the send scope to a new workspace key and every
	// send by one (MAIL_KEYS_MAY_SEND=false).
	keysMayNotSend bool
	// keysActUnderCreator holds every workspace key's actions to its
	// creator's actions consent (MAIL_KEYS_ACT_UNDER_CREATOR_CONSENT).
	keysActUnderCreator bool
	// externalSignInOnly is whether people sign in only through an
	// extension (external.go): every password and invitation route is
	// refused.
	externalSignInOnly bool
	// passwordSignIn is whether people sign in here with a password
	// (Deps.PasswordSignIn); without it or externalSignInOnly this server
	// has no people, and no session.
	passwordSignIn bool
	// nameFollowsIdentity is whether a person signed in through an
	// extension is named as their identity provider names them, at every
	// sign-in, and never renames themselves here (external.go).
	nameFollowsIdentity bool
	// teamsWithheld is an edition that does not offer team workspaces
	// (withheldteams.go): nothing of a team is used, while personal
	// workspaces and the operator's are as they were.
	teamsWithheld bool
	// keysPersonalOnly is an edition whose API keys belong to a personal
	// workspace alone (workspacekeys.go): no key is created in a team, none
	// is given more on a team's mailbox, and none reaches one.
	keysPersonalOnly bool
	// freshness is asked before an act that widens access or touches a
	// team's shared data (freshness.go); nil asks nothing.
	freshness Freshness
	// linkGate is asked before a mailbox is linked, and told once it was
	// (linkgate.go); nil asks and tells nothing.
	linkGate LinkGate
	// syncPauseOffered is an edition that offers a person's pause of one
	// mailbox's sync (Deps.SyncPauseOffered).
	syncPauseOffered bool
	// issuer is the extension whose keys this server mirrors
	// (issuedkeys.go); nil follows none.
	issuer KeyIssuer
	// keysIssuedElsewhere is an edition whose API keys are made by their
	// issuer: none of this server's own is created or given more, and one
	// outside the operator workspace is refused.
	keysIssuedElsewhere bool
	// issuedKeysRefused is an edition that refuses every issued key, while
	// its issuer's records still apply.
	issuedKeysRefused bool
}

// Deps is what the service needs.
type Deps struct {
	Accounts *account.Registry
	Keys     *auth.Keys
	Users    *auth.Users
	// Workspaces is the repository of workspaces, their members and the
	// grants on their mailboxes, with the workspace source the daemon runs
	// with. nil is one over Store with the local source.
	Workspaces *workspace.Repository
	// Store is the database, for what belongs to no repository of its own:
	// consent to sync and the index it governs.
	Store *store.Store
	Bus   *events.Bus
	// Sync is the sync engine. nil runs without one: every account's sync
	// is off, and asking for a pass says sync is unavailable.
	Sync SyncController
	Log  *slog.Logger
	Now  func() time.Time
	// PublicURL is MAIL_PUBLIC_URL, already validated. Empty means the
	// console, if there is one, is only ever reached on this machine.
	PublicURL string
	// DownloadSpoolBytes bounds what downloads in flight may hold in the
	// spool at once (MAIL_DOWNLOAD_SPOOL_MAX_BYTES); 0 is
	// DefaultDownloadSpoolBytes. DownloadsPerCaller is how many one caller
	// may have in flight; 0 is DefaultDownloadsPerCaller.
	DownloadSpoolBytes int64
	DownloadsPerCaller int
	// SpoolDir is where a send's attachments are held while it runs
	// (<data>/tmp, beside the provider's spooled sections); the daemon's
	// start removes any a crash left. Empty is the system's temporary
	// directory.
	SpoolDir string
	// SendSpoolBytes bounds what sends in flight may hold there at once; 0
	// is DefaultSendSpoolBytes.
	SendSpoolBytes int64
	// SendHashKey keys the hash a send record keeps of what was composed,
	// so that neither the record nor a log line holding a key made from it
	// can confirm a guess of the message without it. The daemon gives it
	// the send-hash root, made once and kept in the database sealed like a
	// credential (store.SendHashRoot), so it opens only with a key that
	// never sits beside the database. Empty is a random key for this
	// process: a record is then recognised only until it restarts.
	SendHashKey []byte
	// ConsentVersions are the revisions of the texts a person agrees to
	// (MAIL_CONSENT_VERSION_*); an empty one is its default.
	ConsentVersions config.ConsentVersions
	// KeysMayNotSend is MAIL_KEYS_MAY_SEND=false: an edition whose key terms
	// do not cover sending. A workspace key is then never created with the
	// send scope, and every send by one is refused. False, the default, lets
	// a key send where it holds the send flag, with the send scope.
	KeysMayNotSend bool
	// KeysActUnderCreatorConsent is MAIL_KEYS_ACT_UNDER_CREATOR_CONSENT=true:
	// a workspace key acts only while its creator allows actions.
	KeysActUnderCreatorConsent bool
	// ExternalSignInOnly says people sign in only through an extension of
	// the daemon (SignInExternal): the challenge, signing in with a
	// password, signing up or accepting an invitation, changing or
	// recovering a password, the password's step-up, a reset invitation and
	// creating an invitation are refused, not_authorized, and a session the
	// extension's sign-in opened is a session as any other, whatever
	// PasswordSignIn says. Only internal/app sets it, from its Options.
	ExternalSignInOnly bool
	// PasswordSignIn says people sign in to this server with a password
	// (MAIL_PASSWORD_SIGN_IN): the challenge, signing in, signing up,
	// recovering and resetting a password, and inviting people. False, the
	// default, and without ExternalSignInOnly, this server has no people:
	// every one of those routes is refused, not_authorized (errNoPeople),
	// and a session token is refused as an unknown one is, so that one a
	// database kept from before reaches nothing. API keys are as they were.
	// Only internal/app sets it, from the configuration.
	PasswordSignIn bool
	// NameFollowsIdentity says a person's name follows their external
	// identity: every sign-in through an extension (SignInExternal) names
	// the person as the provider names them then, an empty name leaving
	// them none, and the person never renames themselves here
	// (UpdateProfile is a conflict for anyone linked to an identity). A
	// step-up never touches a name, nor does anything else. A person
	// without an identity (one who signs in with a password) names
	// themselves as ever. False, the default, keeps a person's name as
	// their first sign-in gave it, theirs to change. Only internal/app sets
	// it, from its Options.
	NameFollowsIdentity bool
	// TeamsWithheld is an edition that does not offer team workspaces yet:
	// every use of a team is refused, not_authorized — linking a mailbox
	// into one, its mailboxes, its keys, who holds what on them, its
	// members and invites, its consent to sync, writing or supplying a
	// mailbox key there — and a team is listed marked withheld. Personal
	// workspaces and the operator's are as they were. False, the default,
	// changes nothing. Only internal/app sets it, from its Options.
	TeamsWithheld bool
	// KeysInPersonalWorkspaceOnly is an edition whose API keys belong to a
	// personal workspace alone, whatever teams it offers (its key terms
	// cover nothing else): creating a key in a team, and raising a flag a
	// key holds on a team's mailbox, are refused, not_authorized, as
	// something this server does not offer, and no key reaches a team's
	// mailbox — a team's key a database still holds, or a carried-over one
	// holding a team's mailbox, sees none and is refused one by name.
	// Listing a team's keys, revoking them and taking what they hold away
	// stay, so that whatever a database holds can still be seen and
	// stopped. False, the default, changes nothing. Only internal/app sets
	// it, from its Options.
	KeysInPersonalWorkspaceOnly bool
	// Freshness, when set, is asked before an act of a person signed in
	// that widens who may read a mailbox or touches a team's shared data
	// (freshness.go). nil, the default, asks nothing. Only internal/app
	// sets it, from its Options.
	Freshness Freshness
	// LinkGate, when set, is asked before a mailbox is linked into a
	// workspace, and told once a link committed (linkgate.go). nil, the
	// default, asks and tells nothing. Only internal/app sets it, from its
	// Options.
	LinkGate LinkGate
	// SyncPauseOffered is an edition that offers a person's pause of one
	// mailbox's sync: its people agree to a sync text that a pause makes no
	// promise of false. Unset, PauseMailboxSync is not_authorized for
	// everyone; a recovery still pauses and a resume still ends a pause.
	// Only internal/app sets it, from its Options.
	SyncPauseOffered bool
	// KeyIssuer, when set, is the extension that makes API keys elsewhere,
	// which this server mirrors (issuedkeys.go): a credential it claims is
	// checked against the keys it made, and never reaches this server's own
	// keys or sessions. nil, the default, follows none. Only internal/app
	// sets it, from its Options, and only beside ExternalSignInOnly.
	KeyIssuer KeyIssuer
	// KeysIssuedElsewhere is an edition whose API keys are made by their
	// issuer: creating a key of this server's own, and raising what one
	// holds, are refused, not_authorized, before anything else is asked;
	// one outside the operator workspace (a database restored with live ones)
	// is refused as invalid, and the daemon revokes every live one at start
	// (RevokeOwnWorkspaceKeys). Listing, revoking and taking access away
	// stay. The operator's keys are as they were. Only internal/app sets it,
	// from its Options.
	KeysIssuedElsewhere bool
	// IssuedKeysRefused is an edition that refuses every key its issuer made
	// (held, as its issuer hears it), while their records still apply: the
	// way back from taking them, with nothing to undo. Only internal/app
	// sets it, from its Options.
	IssuedKeysRefused bool
}

// New builds the service.
func New(d Deps) *Service {
	now := d.Now
	if now == nil {
		now = time.Now
	}
	log := d.Log
	if log == nil {
		log = slog.Default()
	}
	local := d.PublicURL == ""
	if u, err := url.Parse(d.PublicURL); err == nil && d.PublicURL != "" {
		local = config.IsLoopbackHost(u.Hostname())
	}
	if d.Accounts != nil && d.Users != nil {
		// Who may still have a grant or an account stored for them is a
		// rule about people, which the registry cannot know by itself. It
		// runs in the transaction that stores, so a consent finishing while
		// its person is being disabled stores nothing.
		d.Accounts.CheckOwnersWith(d.Users.RequireActiveTx)
	}
	if d.Accounts != nil {
		// And who may finish a consent attempt: whoever started it must
		// still manage the mailbox when its grant is stored, which nothing
		// else re-checks for an attempt the daemon completes by itself.
		d.Accounts.CheckFlowsWith(func(ctx context.Context, tx *sql.Tx, accountID, owner string) error {
			return workspace.ManagesTx(ctx, tx, accountID, owner)
		})
	}
	hashKey := d.SendHashKey
	if len(hashKey) == 0 {
		hashKey = make([]byte, 32)
		//nolint:errcheck // crypto/rand.Read never returns an error
		_, _ = rand.Read(hashKey)
	}
	workspaces := d.Workspaces
	if workspaces == nil && d.Store != nil {
		workspaces = workspace.NewRepository(d.Store, nil)
	}
	s := &Service{
		accounts: d.Accounts, keys: d.Keys, users: d.Users, workspaces: workspaces,
		store: d.Store, bus: d.Bus, sync: d.Sync, log: log, now: now,
		publicURL: d.PublicURL, localConsole: local,
		downloads: newDownloadBudget(d.DownloadSpoolBytes, d.DownloadsPerCaller),
		spoolDir:  d.SpoolDir, sendSpool: newSendBudget(d.SendSpoolBytes),
		sendRetry: defaultSendRetry, readBack: readBackTimeout, pacer: newSendPacer(), sendHashKey: hashKey,
		consent: d.ConsentVersions.OrDefaults(), externalSignInOnly: d.ExternalSignInOnly,
		passwordSignIn:      d.PasswordSignIn,
		nameFollowsIdentity: d.NameFollowsIdentity,
		keysMayNotSend:      d.KeysMayNotSend,
		keysActUnderCreator: d.KeysActUnderCreatorConsent,
		teamsWithheld:       d.TeamsWithheld,
		keysPersonalOnly:    d.KeysInPersonalWorkspaceOnly,
		freshness:           d.Freshness,
		linkGate:            d.LinkGate,
		syncPauseOffered:    d.SyncPauseOffered,
		issuer:              d.KeyIssuer,
		keysIssuedElsewhere: d.KeysIssuedElsewhere,
		issuedKeysRefused:   d.IssuedKeysRefused,
		logins:              newLoginTries(now),
	}
	if d.Accounts != nil && d.LinkGate != nil {
		// A mailbox's first authorization is its link, and the registry is
		// what stores its grant, on every path: a redirect the console
		// posts, or a loopback listener or device poll it completes by
		// itself, which no request here sees end.
		d.Accounts.OnFirstGrant(s.firstGranted)
	}
	return s
}

// Principal is the authenticated caller.
type Principal = auth.Principal

// Authenticate identifies the caller behind a bearer token: raw, as Bearer
// read it, never trimmed.
//
// Here rather than in a transport so REST and MCP accept exactly the same
// credentials. A credential the issuer claims (KeyIssuer) is checked first,
// against the keys it made, and never reaches this server's own keys or
// sessions; any other is trimmed, and its shape picks the check — a key has
// a dot, a session token never does — so a session costs a SHA-256, never
// the Argon2id a key's secret needs. On a server with no people (neither
// PasswordSignIn nor ExternalSignInOnly) a session token is refused as an
// unknown one is, unread.
//
// unknownKey is asked before a key whose prefix or selector matches nothing
// is checked: the transport's per-address limit on checks that can only
// fail. nil admits every one.
func (s *Service) Authenticate(ctx context.Context, raw string, unknownKey auth.Gate) (Principal, error) {
	return s.authenticate(ctx, raw, unknownKey, false)
}

// authenticate is Authenticate, and with tool AuthenticateTool's refusal of
// a console session.
func (s *Service) authenticate(ctx context.Context, raw string, unknownKey auth.Gate, tool bool) (Principal, error) {
	if selector, claimed := s.claim(raw); claimed {
		p, err := s.authenticateIssued(ctx, raw, selector, unknownKey)
		if err != nil {
			return Principal{}, err
		}
		p.Tool = tool
		return p, nil
	}
	token := strings.TrimSpace(raw)
	if tool && !auth.IsAPIKey(token) {
		return Principal{}, errToolNeedsKey
	}
	var (
		p   Principal
		err error
	)
	switch {
	case auth.IsAPIKey(token):
		p, err = s.keys.Authenticate(ctx, token, unknownKey)
		if err == nil && s.keysIssuedElsewhere && p.IsWorkspaceKey() {
			// A key of this server's own outside the operator workspace,
			// where an issuer makes them: one a database restored under a
			// running edition still holds live. Refused after its
			// comparison, as any dead key is.
			err = auth.ErrInvalidKey
		}
	case s.users != nil && s.hasPeople():
		p, err = s.users.AuthenticateSession(ctx, token)
	default:
		err = auth.ErrInvalidSession
	}
	if err != nil {
		return Principal{}, fromCredential(err)
	}
	if p.IsWorkspaceKey() && p.TermsVersion == "" {
		// A workspace key reaches mail only if the person who created it
		// agreed to the key terms, which say what a tool holding it can do.
		// Migration 0012 revoked every person's key nobody agreed to them
		// through; this refuses one on every transport, not only on the
		// tools', should one ever be live. An issued key's terms were
		// judged once, when it was stored, and one not current holds
		// nothing.
		return Principal{}, errKeyNotAgreed
	}
	p.Tool = tool
	return p, nil
}

// AuthenticateTool identifies the caller behind a bearer token presented by a
// tool: the MCP server's credential check.
//
// Stricter than Authenticate, because a tool is somebody's AI assistant or
// script, and the privacy promise is that a tool reaches a mailbox only
// through a key of its workspace, holding what a reader of it gave:
//
//   - A console session is not a tool's credential. It stands for a person
//     at a keyboard, and copying one out of a browser into an assistant's
//     configuration must not work.
//   - A workspace key reaches the mailboxes it holds something on, as over
//     REST, and works only if the person who created it agreed to the key
//     terms — here as everywhere (Authenticate). So does a key an issuer
//     made (KeyIssuer).
//   - An instance key sees only the operator workspace's mailboxes, here as
//     over REST, never a person's (see visibility).
func (s *Service) AuthenticateTool(ctx context.Context, raw string, unknownKey auth.Gate) (Principal, error) {
	return s.authenticate(ctx, raw, unknownKey, true)
}

// Errors of Authenticate and AuthenticateTool. Neither names where a key is
// made, nor by whom: a self-hosted server may have no console at all, and
// where an issuer makes the keys (KeyIssuer) they are made outside this
// server, so any place they named would be wrong somewhere.
var (
	errToolNeedsKey = E(CodeUnauthorized,
		"the MCP server takes an API key of the workspace whose mailboxes the tool uses, never a sign-in "+
			"session's token", nil)
	errKeyNotAgreed = E(CodeNotAuthorized,
		"this key was not created by a person who agreed to the key terms, so it reaches no mail; a tool needs "+
			"a key whose creator agreed to them", nil)
)

// Recheck re-reads a caller that already authenticated, immediately before a
// response is written: a key revoked or a session ended while the request ran
// must not see its answer.
func (s *Service) Recheck(ctx context.Context, p Principal) error {
	if err := refuseDelegated(p); err != nil {
		return err
	}
	var err error
	switch {
	case p.IsSession() && !s.hasPeople():
		// Never authenticated here; refused as Authenticate refuses it.
		err = auth.ErrInvalidSession
	case p.IsSession():
		err = s.users.RecheckSession(ctx, p)
	case p.Issuer != "" && s.issuedKeysRefused,
		p.Issuer == "" && s.keysIssuedElsewhere && p.IsWorkspaceKey():
		// An issued key where the edition refuses them all, and an own key
		// outside the operator workspace where an issuer makes them: refused
		// as Authenticate refuses them, for a principal held since before.
		err = auth.ErrInvalidKey
	default:
		err = s.keys.Recheck(ctx, p)
	}
	if err != nil {
		return fromCredential(err)
	}
	return nil
}

// fromCredential renders an authentication failure. One message per kind of
// credential and never which check failed: saying "revoked" rather than
// "unknown" would confirm to a thief that the thing they hold was once real.
func fromCredential(err error) error {
	var throttled *auth.ThrottledError
	switch {
	case errors.As(err, &throttled):
		// The same words as every other limit on this path: which limit bit
		// is not the caller's business.
		return Retryable("too many requests", throttled.RetryAfter, err)
	case errors.Is(err, auth.ErrHashBusy), errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		// The check never ran, so this says nothing about the credential.
		return Retryable("the server is busy checking other credentials; try again shortly", hashWaitRetry, err)
	case errors.Is(err, auth.ErrInvalidKey):
		return E(CodeUnauthorized, "invalid or expired api key", err)
	case errors.Is(err, auth.ErrKeyNarrowed):
		// The key works; what was opened with it no longer matches it. Not
		// unauthorized, which tells a client its key is dead: it connects
		// again, and goes on with what the key still names.
		return E(CodeConflict, "this key no longer reaches a mailbox it was authenticated with; "+
			"authenticate again: reconnect the stream, or restart the session", err)
	case errors.Is(err, auth.ErrInvalidSession):
		return E(CodeUnauthorized, "the session has ended; sign in again", err)
	default:
		return E(CodeInternal, "checking the credential failed", err)
	}
}

// authorize checks the scope and returns the error a transport should render.
//
// Authorisation lives here rather than in the transports so that REST and MCP
// cannot disagree about who may do what — which they would, eventually, if
// each carried its own copy of the rule.
func (s *Service) authorize(p Principal, need auth.Scope) error {
	if !p.Scope.Covers(need) {
		return Ef(CodeNotAuthorized, nil, "this key has %s scope; %s is required", p.Scope, need)
	}
	return nil
}

// authorizeAccount checks the scope and that the caller may touch this
// account with the flags need names, and returns the account.
//
// Not found rather than forbidden, so that nobody can learn which account ids
// exist by probing: a key restricted to other accounts, a mailbox of a
// workspace the caller is not an active member of, or one they hold no grant
// on. A mailbox the caller does see, without a flag the operation needs, is
// not_authorized: they already know it exists. See visibility. So is a team
// mailbox they would see, where teams are withheld: nothing of a team is
// used there, whatever the database holds.
func (s *Service) authorizeAccount(ctx context.Context, p Principal, scope auth.Scope, accountID string, need workspace.Flags) (account.Account, error) {
	if err := s.authorize(p, scope); err != nil {
		return account.Account{}, err
	}
	if !p.MayAccess(accountID) {
		return account.Account{}, E(CodeNotFound, "no such account", nil)
	}
	v := s.visibility(p)
	// Read without leaving teams out, so that a team mailbox the caller
	// would see is refused as withheld rather than not found.
	v.NoTeams = false
	a, err := s.accounts.Repo().GetVisible(ctx, accountID, v)
	switch {
	case errors.Is(err, account.ErrNotFound):
		// An issued key's issuer hears of a mailbox of its own workspace it
		// holds nothing on, and of nothing else.
		s.issuedNotFound(ctx, p, accountID, need)
		return account.Account{}, E(CodeNotFound, "no such account", err)
	case err != nil:
		return account.Account{}, E(CodeInternal, "reading the account failed", err)
	}
	if err := s.mailboxWithheld(ctx, a); err != nil {
		return account.Account{}, err
	}
	if s.keysPersonal(p) && teamMailbox(a) {
		// A team's key, or a carried-over one holding a team's mailbox,
		// that a database still holds: refused by name, as creating one is.
		s.issuedUseRefused(ctx, p, a.ID, need, UseNotOffered)
		return account.Account{}, errTeamKeys
	}
	if err := s.requireFlags(ctx, p, a, need); err != nil {
		return account.Account{}, err
	}
	return a, nil
}

// visibility is the rule for which mailboxes a caller may know exist, as the
// repository applies it in SQL, the same for listing and for fetching one.
//
// An instance key — the operator's, over REST and MCP alike — sees the
// operator workspace's mailboxes and nothing else. A person signed in sees a
// mailbox when they are an active member of its workspace and hold a grant
// on it or manage it by their role, owner or admin. A workspace key sees the
// mailboxes it holds something on, read live, whoever holds the principal and
// for however long. A role reaches no mailbox's index: an owner of a team or
// of the instance reads nothing by being one. Where teams are withheld, no
// team's mailbox is seen, by a person or a key; where an edition keeps keys
// to personal workspaces, none is seen by a key, whatever a database holds.
func (s *Service) visibility(p Principal) account.Visibility {
	switch {
	case p.IsInstance():
		return account.Visibility{Unowned: true}
	case p.IsPerson():
		return account.Visibility{UserID: p.UserID, NoTeams: s.teamsWithheld}
	}
	return account.Visibility{Key: p.KeyPrefix, NoTeams: s.teamsWithheld || s.keysPersonal(p)}
}

// keysPersonal reports whether p is a key that reaches personal workspaces
// alone: every workspace key where an edition keeps keys there
// (Deps.KeysInPersonalWorkspaceOnly), and a key an issuer made, always.
func (s *Service) keysPersonal(p Principal) bool {
	return p.IsWorkspaceKey() && (s.keysPersonalOnly || p.Issuer != "")
}

// readable is visibility narrowed to the mailboxes whose index the caller may
// open: a person's or a key's read flag. An instance key reads every mailbox
// it sees.
func (s *Service) readable(p Principal) account.Visibility {
	v := s.visibility(p)
	v.Need = workspace.Flags{Read: true}
	return v
}

// requireSession guards what only a signed-in person may do: their own
// profile, password and sessions, and every key: a key never mints, lists or
// changes a key, so a leaked one cannot keep access after it is revoked. A
// person acting through an extension is refused it too
// (ErrNeedsOwnSession): a step-up, a key's ceremony and a sealed grant are a
// session's alone.
func requireSession(p Principal) error {
	if p.IsDelegated() {
		return errNeedsOwnSession
	}
	if !p.IsSession() {
		return E(CodeNotAuthorized, "this needs a signed-in user; an API key cannot use it", nil)
	}
	return nil
}

// requireAPerson guards what a person does, signed in or through an
// extension that carries their request (ActFor), and never a key: a person's
// own consents, and a team's sync, paused, resumed or switched on its
// behalf.
func requireAPerson(p Principal) error {
	if !p.IsPerson() {
		return E(CodeNotAuthorized, "this needs a signed-in user; an API key cannot use it", nil)
	}
	return nil
}

// fromProvider maps a provider failure onto the transport vocabulary. The
// provider's error always goes along as the cause: the caller's message is
// this layer's, and what the server actually said belongs in the log.
func fromProvider(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, provider.ErrNeedsReauth):
		return needsReauth(err)
	case errors.Is(err, provider.ErrNotConnected):
		return E(CodeConflict,
			"the mail server refused to open the mailbox for this account; check that IMAP is enabled for it", err)
	case errors.Is(err, provider.ErrAuthFailed):
		return E(CodeConflict, "the mail server rejected the stored credentials", err)
	case errors.Is(err, provider.ErrTooManyConnections):
		return Retryable("the account has too many open connections to its mail server", time.Minute, err)
	case errors.Is(err, provider.ErrRateLimited):
		return Retryable("the mail server is throttling this account", time.Minute, err)
	case errors.Is(err, provider.ErrFolderNotFound):
		return E(CodeNotFound, "no such folder", err)
	case errors.Is(err, provider.ErrMessageGone):
		return E(CodeNotFound, "that message no longer exists on the server", err)
	case errors.Is(err, provider.ErrTooLarge):
		return E(CodeBadRequest, "the message is larger than the provider accepts", err)
	case errors.Is(err, provider.ErrUnsupported):
		return E(CodeBadRequest, "the mail server does not support that operation", err)
	default:
		// Deliberately "upstream": the fault is not ours, and a caller reading
		// the message should be able to tell.
		return E(CodeInternal, "upstream: the mail server could not be reached", err)
	}
}

// ctxWithDeadline bounds a provider call so a slow server cannot hold a
// request open past its own timeout.
func ctxWithDeadline(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < d {
		return context.WithCancel(ctx)
	}
	return context.WithTimeout(ctx, d)
}
