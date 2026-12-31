package account

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/mail"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/oauth2"

	"github.com/thehappieco/mailie/internal/events"
	"github.com/thehappieco/mailie/internal/netguard"
	"github.com/thehappieco/mailie/internal/obs"
	"github.com/thehappieco/mailie/internal/provider"
	imapprovider "github.com/thehappieco/mailie/internal/provider/imap"
	"github.com/thehappieco/mailie/internal/store"
	"github.com/thehappieco/mailie/internal/workspace"
)

// flowTTL is how long a consent flow stays open. Long enough to find a
// password manager, short enough that an abandoned attempt does not sit in the
// database with a usable PKCE verifier in it.
const flowTTL = 10 * time.Minute

// stopWait bounds how long removing an account or restarting its consent
// waits for the previous attempt's listener to close.
const stopWait = 5 * time.Second

// Registry owns the accounts: registration, consent, credentials, and the
// mailbox objects the rest of the server talks to.
//
// It holds one token source per account, kept alive for as long as the account
// exists. That lifetime is not incidental: oauth2 uses the context it was
// given at construction for every later refresh, so a source built inside a
// request stops refreshing the moment that request ends.
type Registry struct {
	repo         *Repository
	google       OAuthClient
	microsoft    OAuthClient
	publicURL    string
	deviceCode   bool
	allowPrivate bool
	spoolDir     string
	debug        io.Writer
	insecure     bool
	// googleRevokeURL is where a Google grant is revoked once its mailbox is
	// deleted for good (revoke.go); empty revokes none.
	googleRevokeURL string
	log             *slog.Logger
	// baseCtx outlives every request and is cancelled only when the daemon
	// stops.
	baseCtx context.Context

	mu        sync.Mutex
	mailboxes map[string]provider.Mailbox
	sources   map[string]*tokenSource
	// googleWeb and microsoftWeb are guarded by mu, unlike the installed
	// clients: a sealed secret may open while the daemon runs
	// (OpenWebClient). webStates is where each stands (webclient.go).
	googleWeb    OAuthClient
	microsoftWeb OAuthClient
	webStates    map[provider.Kind]WebClientState
	// forgets counts the calls to forget, guarded by mu: a mailbox built
	// while one ran is built again, never cached (Mailbox).
	forgets uint64
	// grants orders storing a new grant, or a new password, against
	// recording that the mail server refused the old grant, so a refusal
	// noticed late cannot stop an account whose new grant was stored
	// meanwhile. A lock in a channel of one, held by whoever put a value in
	// it, because it is held across a call to a key service: whoever waits
	// behind another mailbox's must be able to leave (lockGrants). Taken
	// before mu, never while holding it.
	grants chan struct{}
	// waiting is the consent attempt the daemon is completing by itself for
	// each account — a loopback listener or a device-code poll — so that
	// removing the account or starting again can stop it. One per account:
	// two would each hold a listener and each get a say in the account's
	// state. It is the newest attempt's or there is none: open takes an
	// older one's out as it makes another the newest, and launch puts in no
	// other's.
	waiting map[string]*waiter
	// newest is the last attempt started on each account since the daemon
	// did, which alone may say how the account's authorization ended (fail).
	// Written under attemptMu too, held from saving an attempt until it is
	// the newest here. Taken before mu, never while holding it.
	newest    map[string]newestAttempt
	attemptMu sync.Mutex

	// ownerCheck is who may still have something stored for them; see
	// CheckOwnersWith. Guarded by mu.
	ownerCheck OwnerCheck
	// flowCheck is who may still finish a consent attempt on an account;
	// see CheckFlowsWith. Guarded by mu.
	flowCheck FlowCheck
	// grantSlot is where a new grant's, or a new password's, login check
	// runs; see CheckGrantsIn. Guarded by mu.
	grantSlot ConnectionSlot
	// firstGrant is told of a mailbox's first grant; see OnFirstGrant.
	// Guarded by mu.
	firstGrant FirstGrant

	// redirect dials another IMAP address in place of an account's. Nothing
	// in the daemon sets it: the package's own tests do, through
	// export_test.go, to stand an in-process server in for a provider whose
	// servers are constants and cannot be overridden, such as iCloud's.
	redirect map[string]string

	// linkTakeTimeout is how long a link's return waits for the writer to
	// take its link: LinkTakeTimeout, shorter only in the package's tests.
	linkTakeTimeout time.Duration
	// proofWaits are the waits between a proof's tries: proofWaits, shorter
	// only in the package's tests.
	proofWaits []time.Duration
}

// newestAttempt is the last attempt started on an account.
type newestAttempt struct {
	// state is its OAuth state.
	state string
	// taken is whether this daemon took it, to finish it. One whose row is
	// gone and was not taken here was dropped with whoever started it
	// (store.EndAttemptsTx), and will never say how it ended.
	taken bool
}

// waiter is one attempt the daemon is completing by itself.
type waiter struct {
	// state is the attempt's OAuth state, which tells it apart from a later
	// attempt on the same account.
	state  string
	cancel context.CancelFunc
	// done is closed once the attempt's goroutine has returned and its
	// listener, if it had one, is closed.
	done chan struct{}
}

// RegistryOptions configure the registry.
type RegistryOptions struct {
	// Google and Microsoft are the installed (public) clients the loopback,
	// pasted and device flows use.
	Google    OAuthClient
	Microsoft OAuthClient
	// GoogleWeb and MicrosoftWeb are the console's confidential clients,
	// which redirect to PublicURL. A web client without a PublicURL offers
	// nothing.
	GoogleWeb    OAuthClient
	MicrosoftWeb OAuthClient
	PublicURL    string
	// DeviceCode offers Microsoft's device-code flow. Off by default: Entra
	// security defaults block it, and a flow that fails for most tenants is
	// worse than no flow.
	DeviceCode bool
	// AllowPrivate lets accounts point at loopback, private, link-local and
	// CGNAT addresses. Off, every IMAP and SMTP connection is checked at dial
	// time, on the resolved address.
	AllowPrivate bool
	SpoolDir     string
	// Debug tees the raw IMAP protocol. It carries the XOAUTH2 line, so
	// configuration refuses it outside development.
	Debug io.Writer
	// AllowInsecureAuth permits authenticating over an unencrypted
	// connection. Nothing in the daemon sets this: it exists so tests can
	// drive the in-process IMAP server, which speaks plain TCP.
	AllowInsecureAuth bool
	// Log receives what the background consent paths cannot return to
	// anyone: why a loopback or device flow failed. Nil discards it.
	Log *slog.Logger
	// GoogleRevokeURL is where a Google mailbox's grant is revoked once the
	// mailbox is deleted for good (revoke.go): the daemon sets
	// GoogleRevokeEndpoint. Empty revokes none, and opens no token to: what
	// a registry built for anything but the daemon does. Its connections are
	// held to AllowPrivate as an account's are.
	GoogleRevokeURL string
	// RedirectIMAP dials another address in place of an account's server,
	// the submission server too where it is named, keyed by host:port, or by
	// host:* to a host:* that keeps the account's port. Nothing in the daemon
	// sets it: it exists so tests can stand an in-process server in for a
	// provider whose servers are constants — Gmail's, Microsoft's, Apple's —
	// which finishing a consent now dials, to prove the grant opens the
	// mailbox, and which a grant is never sent past.
	RedirectIMAP map[string]string
}

// NewRegistry builds the registry. ctx bounds the daemon, not a request.
func NewRegistry(ctx context.Context, repo *Repository, opts RegistryOptions) *Registry {
	log := opts.Log
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	} else {
		repo.logTo(log)
	}
	var redirect map[string]string
	if len(opts.RedirectIMAP) > 0 {
		redirect = make(map[string]string, len(opts.RedirectIMAP))
		for from, to := range opts.RedirectIMAP {
			redirect[from] = to
		}
	}
	return &Registry{
		redirect:     redirect,
		repo:         repo,
		google:       opts.Google,
		microsoft:    opts.Microsoft,
		googleWeb:    opts.GoogleWeb,
		microsoftWeb: opts.MicrosoftWeb,
		webStates: map[provider.Kind]WebClientState{
			provider.KindGmail:     startingState(opts.GoogleWeb),
			provider.KindMicrosoft: startingState(opts.MicrosoftWeb),
		},
		publicURL:       strings.TrimSuffix(opts.PublicURL, "/"),
		deviceCode:      opts.DeviceCode,
		allowPrivate:    opts.AllowPrivate,
		spoolDir:        opts.SpoolDir,
		debug:           opts.Debug,
		insecure:        opts.AllowInsecureAuth,
		googleRevokeURL: opts.GoogleRevokeURL,
		log:             log,
		baseCtx:         ctx,
		mailboxes:       map[string]provider.Mailbox{},
		sources:         map[string]*tokenSource{},
		grants:          make(chan struct{}, 1),
		waiting:         map[string]*waiter{},
		newest:          map[string]newestAttempt{},
		linkTakeTimeout: LinkTakeTimeout,
		proofWaits:      proofWaits,
	}
}

// OwnerCheck reports, inside a transaction, why a person may no longer have
// anything stored on their behalf — disabled, or gone — or nil if they may.
type OwnerCheck func(ctx context.Context, tx *sql.Tx, userID string) error

// CheckOwnersWith installs the rule for who is still a person things may be
// stored for. The rule is not this package's: people belong to internal/auth,
// and internal/service, which knows both, installs it once, before anything
// can run. Without one, nothing is checked.
//
// It runs in the same transaction that stores a consent's grant or creates a
// person's account. Disabling someone is a transaction too, and the database
// has one writer, so the two are ordered: a code that was being exchanged
// while the person was switched off stores nothing, where a check made before
// the exchange would have let it through.
func (r *Registry) CheckOwnersWith(check OwnerCheck) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.ownerCheck = check
}

// ownerStillActive is the check for one person, for a repository write to
// run in its transaction, under that write's own context; nil when there is
// nobody to check.
func (r *Registry) ownerStillActive(userID string) func(context.Context, *sql.Tx) error {
	r.mu.Lock()
	check := r.ownerCheck
	r.mu.Unlock()
	if userID == "" || check == nil {
		return nil
	}
	return func(ctx context.Context, tx *sql.Tx) error {
		if err := check(ctx, tx, userID); err != nil {
			return fmt.Errorf("%w: %w", ErrOwnerInactive, err)
		}
		return nil
	}
}

// FlowCheck reports, inside the transaction that stores what a consent
// attempt produced, why whoever started it — owner, empty for an instance key
// — may no longer finish it on the account, or nil if they may.
type FlowCheck func(ctx context.Context, tx *sql.Tx, accountID, owner string) error

// CheckFlowsWith installs the rule for who may still finish a consent attempt
// on an account. Like CheckOwnersWith's, the rule is not this package's: who
// manages a mailbox is decided in internal/service, which installs it once,
// before anything can run. Without one, nothing is checked.
//
// It runs in the transaction that stores the grant, ordered by the database's
// one writer against every change to grants and memberships, so an attempt
// whose starter lost manage on the mailbox, or their place in its workspace,
// after starting it stores nothing — whichever path finishes it: a redirect
// the console posts, or a loopback listener or device poll the daemon
// completes by itself, which no request re-checks.
func (r *Registry) CheckFlowsWith(check FlowCheck) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.flowCheck = check
}

// flowStillAllowed is the check for one attempt, for the write that stores
// its grant to run in its transaction, under that write's own context; nil
// when there is no rule.
func (r *Registry) flowStillAllowed(accountID, owner string) func(context.Context, *sql.Tx) error {
	r.mu.Lock()
	check := r.flowCheck
	r.mu.Unlock()
	if check == nil {
		return nil
	}
	return func(ctx context.Context, tx *sql.Tx) error {
		if err := check(ctx, tx, accountID, owner); err != nil {
			return fmt.Errorf("%w: %w", ErrStarterLostAccess, err)
		}
		return nil
	}
}

// ConnectionSlot runs check in place of an account's interactive connection:
// that connection is logged out first, and nothing else takes its place
// until check returns.
type ConnectionSlot func(ctx context.Context, accountID string, check func(context.Context) error) error

// CheckGrantsIn installs where proving a new grant runs, and a mailbox's new
// password (ReplacePassword). The daemon hands it the sync engine's
// interactive slot, so that re-authorising an account whose worker holds its
// sync and idle connections logs the engine's interactive connection out
// first: the check is the account's third connection, never a fourth. It
// cannot run on that connection — it has to log in with the new grant.
// Without a slot, the check simply runs.
func (r *Registry) CheckGrantsIn(slot ConnectionSlot) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.grantSlot = slot
}

// FirstGrant is told of a consent whose grant was the first credential its
// mailbox ever stored: a mailbox added by its address, authorized for the
// first time. a is the mailbox as read before the grant was stored (its
// workspace and its person never change); owner is who started the
// attempt, empty for an instance key.
type FirstGrant func(ctx context.Context, a Account, owner string)

// OnFirstGrant installs who is told of a mailbox's first grant, once the
// write that stored it committed, whichever path finished its consent: a
// redirect posted or pasted (CompleteFlow), or a loopback listener or a
// device poll the daemon completes by itself, which no request sees end.
// Whether a grant is the first is read in that write, before its credential
// is stored, so two attempts finishing together tell it once: the one whose
// write came second stored over a credential and is a re-authorization.
// internal/service installs it once, before anything can run, for its link
// gate. fn runs on the goroutine that stored the grant, outside every write
// and every lock of the registry's; nothing it does changes the consent's
// outcome. Without one, nobody is told.
func (r *Registry) OnFirstGrant(fn FirstGrant) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.firstGrant = fn
}

// Repo exposes the repository for read-only callers.
func (r *Registry) Repo() *Repository { return r.repo }

// OnChange registers fn to hear about every account created, removed, or
// changing state or folder overrides, once the change has committed; see
// Repository.OnChange for what fn must not do. The daemon points this at the
// sync engine, which is how a consent finishing in the background or a grant
// found dead starts or stops a worker without anyone polling.
func (r *Registry) OnChange(fn func(accountID string)) { r.repo.OnChange(fn) }

// Availability is which consent flows a provider can offer on this daemon.
// Which of them a given caller is offered is decided in internal/service.
type Availability struct {
	// Installed is the CLI's installed client: the loopback and pasted
	// flows.
	Installed bool
	// Web is the console's web client together with a public origin to
	// redirect to. A client whose sealed secret has not opened is none: a
	// consent begun with it could not end.
	Web bool
	// Device is the device-code flow: Microsoft only, and only when the
	// deployment turned it on.
	Device bool
}

// OAuth reports whether any flow at all can authorise an account.
func (a Availability) OAuth() bool { return a.Installed || a.Web || a.Device }

// Availability reports what the configured clients allow for a provider.
func (r *Registry) Availability(kind provider.Kind) Availability {
	state := r.WebClientState(kind)
	web := state != WebClientUnset && state != WebClientUnopened && r.publicURL != ""
	switch kind {
	case provider.KindGmail:
		return Availability{
			Installed: r.google.ClientID != "",
			Web:       web,
		}
	case provider.KindMicrosoft:
		return Availability{
			Installed: r.microsoft.ClientID != "",
			Web:       web,
			Device: r.deviceCode && r.microsoft.ClientID != "" &&
				provider.ProfileFor(kind).DeviceCodeSupported,
		}
	}
	return Availability{}
}

// Errors adding a password account, all found before anything is stored.
var (
	// ErrLoginRefused is a mail server that refused the address and password.
	ErrLoginRefused = errors.New("account: the mail server refused the login")
	// ErrIMAPOff is a mail server that said the account may not be read over
	// IMAP (provider.ErrNotConnected, which it wraps): nothing it says of the
	// password, which is asked again as it is once IMAP is turned on.
	ErrIMAPOff = errors.New("account: the mail server says IMAP is turned off for the account")
	// ErrUnreachable is a mail server that could not be found or reached, or
	// that did not answer the login.
	ErrUnreachable = errors.New("account: the mail server could not be reached")
	// ErrNoTime is a login that was not begun: too little of the caller's own
	// time was left for it (TimeToProve). It says nothing of the mail server,
	// which was asked nothing.
	ErrNoTime = errors.New("account: too little time was left to log in to the mail server")
	// ErrPrivateHost is a host on a loopback, private or link-local network,
	// which this daemon does not connect to unless told it may.
	ErrPrivateHost = errors.New("account: the mail server is on a private network")
	// ErrNotProvidersServer is a mailbox that signs in with a grant and names
	// a mail server that is not its provider's: the token would go to whoever
	// runs it.
	ErrNotProvidersServer = errors.New("account: a mailbox authorized at its provider connects only to the provider's own servers")
)

// AddRequest describes an account to register.
type AddRequest struct {
	Email       string
	DisplayName string
	Provider    provider.Kind
	// Password is for generic IMAP, iCloud's app-specific password included;
	// Microsoft refuses it outright and Gmail only accepts it for accounts
	// that have turned off modern auth.
	Password string
	// IMAPHost and the rest default per provider.
	IMAPHost string
	IMAPPort int
	SMTPHost string
	SMTPPort int
	SMTPTLS  string
	// LoginUser overrides the SASL identity, which on some generic servers is
	// not the address — nor on iCloud for an iCloud+ custom domain, where
	// Apple accepts only the account's own iCloud address.
	LoginUser string
	// Flow is how consent will be collected.
	Flow FlowKind
	// LinkerID is the person connecting the account, who gets read, act and
	// send on it and must be active when it is stored; empty for an instance
	// key. The consent flow is theirs: only they finish it. It is never the
	// mailbox's person unless the mailbox goes into their personal
	// workspace: a team's mailbox names no person.
	LinkerID string
	// LinkedBy is who links it, for attribution: the caller ("usr_…",
	// "key:<prefix>", "cli"); empty is LinkerID.
	LinkedBy string
	// WorkspaceID is the workspace the account goes into; empty is the
	// person's personal workspace, or the operator workspace for an instance
	// key. Who may link where is the service's to decide.
	WorkspaceID string
	// SyncConsent is the workspace's consent to sync a team mailbox, given
	// with the link and recorded in its transaction; zero links it with sync
	// off. Only for a team.
	SyncConsent store.MailboxConsent
	// Check runs first in the transaction that creates the account, after
	// the check that the person is still active: where the service re-reads
	// that the caller may still link into the workspace. It is called with
	// the context of the write it runs in, never one it kept from elsewhere:
	// where a finish detached from the request creates the account, the
	// finish's own. nil checks nothing more.
	Check func(ctx context.Context, tx *sql.Tx) error
	// Key is the mailbox's first key pair and the linker's own grant at
	// epoch 1, made by the linker's browser (docs/key-scheme.md sections 8
	// and 12.11), written in the transaction that creates the mailbox, on
	// the password and the OAuth paths alike; resuming a link's consent
	// later carries none, the row carries it. Only with a LinkerID: an
	// operator mailbox has no key (ErrOperatorKey).
	Key *workspace.LinkKey
	// Keyless says that a person's link carries no key on purpose: the
	// mailbox starts without one, which a person who reads it writes later
	// (section 12.14). Without it a person's link with no Key is
	// ErrNoLinkKey, so that a caller that forgot the key links nothing; with
	// it, one with a Key is ErrKeyBesideKeyless. Which it is, is the
	// service's to decide.
	Keyless bool
	// Beside is what an extension keeps of the mailbox beside it, written
	// last in the transaction that creates it; nil keeps nothing.
	Beside Beside
	// InitialDays is the initial sync window; zero means the default.
	InitialDays int
	// SaveSentCopy overrides the provider default. Nil keeps it.
	SaveSentCopy *bool
	// ICloud makes the account iCloud Mail: generic IMAP, with a password,
	// on Apple's servers. It names no servers of its own.
	ICloud bool
}

// Added is a mailbox as the transaction that creates it leaves it, for what is
// kept beside it.
type Added struct {
	AccountID string
	// WorkspaceID is the workspace it went into, resolved: never empty,
	// where the request left it to be the person's own.
	WorkspaceID string
	// At is when it was created, to the second.
	At time.Time
}

// Beside makes what an extension keeps beside a mailbox that is being created,
// from what only the transaction that creates it knows. It runs in that
// transaction, last, with the database's one writer held: it only computes,
// reads nothing and waits for nothing. The mailbox and what it answers commit
// together or not at all: an error of its own, or a value out of the bounds of
// an extension's state (store.ErrExtensionState), adds no mailbox.
type Beside func(Added) ([]store.ExtensionPut, error)

// checkLinkKey holds a person's link to what it says of the mailbox's key: it
// carries one that is well formed, or says that it carries none.
func checkLinkKey(key *workspace.LinkKey, keyless bool) error {
	switch {
	case key == nil && !keyless:
		return ErrNoLinkKey
	case key != nil && keyless:
		return ErrKeyBesideKeyless
	case key != nil:
		return workspace.CheckLinkKey(*key)
	}
	return nil
}

// Add registers an account and, for OAuth providers, starts consent.
//
// A password account is proved first: its hosts are checked, and it logs in,
// before anything is written. An account that is stored "active" and then
// never syncs because of a typo in the password is a worse answer than a
// refusal while the person is still looking at the form.
//
// An OAuth account's row is written first, in pending_auth. An account that
// exists but has not been authorised is a state the API can describe and a
// person can retry; a consent flow with nothing behind it is not.
func (r *Registry) Add(ctx context.Context, req AddRequest) (Account, *AuthFlow, error) {
	if _, err := mail.ParseAddress(req.Email); err != nil {
		return Account{}, nil, errors.New("account: that is not a valid email address")
	}
	kind := req.Provider
	if kind == "" {
		kind = GuessProvider(req.Email)
	}
	// Without a password it would be stored and sent to OAuth consent, which
	// Apple does not offer this server.
	if req.ICloud && (kind != provider.KindIMAP || req.NamesServers() || req.Password == "") {
		return Account{}, nil, errors.New(
			"account: an iCloud account is generic IMAP on Apple's servers, with a password, and names no others")
	}
	profile := provider.ProfileFor(kind)
	// Checked before anything is dialled: a link that could never be stored
	// costs no login.
	if req.LinkerID != "" {
		if err := checkLinkKey(req.Key, req.Keyless); err != nil {
			return Account{}, nil, err
		}
	} else if req.Key != nil {
		return Account{}, nil, ErrOperatorKey
	}

	a := Account{
		ID:           newAccountID(),
		Email:        strings.TrimSpace(req.Email),
		DisplayName:  req.DisplayName,
		Provider:     kind,
		LoginUser:    orDefault(req.LoginUser, strings.TrimSpace(req.Email)),
		LinkedBy:     req.LinkedBy,
		WorkspaceID:  req.WorkspaceID,
		SyncConsent:  req.SyncConsent,
		InitialDays:  req.InitialDays,
		SaveSentCopy: profile.SaveSentDefault,
	}
	if req.SaveSentCopy != nil {
		a.SaveSentCopy = *req.SaveSentCopy
	}
	applyServerDefaults(&a, req)

	if kind == provider.KindMicrosoft {
		a.Tenant = r.microsoftTenant()
	}

	switch {
	case req.Password != "":
		if kind == provider.KindMicrosoft {
			// Not a limitation of this server: Exchange Online disabled basic
			// auth for IMAP in 2022 and it cannot be turned back on.
			return Account{}, nil, errors.New(
				"account: Microsoft no longer accepts a password for IMAP; this account must use OAuth")
		}
		a.AuthKind = "password"
	default:
		a.AuthKind = "oauth2"
	}
	if err := a.checkServers(); err != nil {
		return Account{}, nil, err
	}

	// A duplicate would be refused by the insert's transaction anyway;
	// asking first saves dialing somebody's mail server to find that out.
	// Only within the workspace it goes into: elsewhere the same address is
	// another mailbox. A removed mailbox keeps its address taken until it is
	// recovered or deleted for good: linking it again is neither. A Gmail
	// account is one mailbox under every spelling of its address.
	ws, err := r.repo.WorkspaceFor(ctx, a.WorkspaceID, req.LinkerID)
	if err != nil {
		return Account{}, nil, err
	}
	if err := r.repo.duplicateOf(ctx, ws, kind, a.Email); err != nil {
		return Account{}, nil, err
	}

	if a.AuthKind == "password" {
		if err := TimeToProve(ctx); err != nil {
			return Account{}, nil, err
		}
	}
	// Resolving its hosts, dialing and logging in together. The caller's own
	// time is never all spent on a server that is slow to answer: what is
	// left stores the mailbox once it did.
	checkCtx, cancel := proofContext(ctx)
	defer cancel()
	// Only hosts somebody typed. The providers' own are constants, and
	// resolving them here would make adding a Gmail account depend on DNS.
	if err := r.checkHosts(checkCtx, req.IMAPHost, req.SMTPHost); err != nil {
		return Account{}, nil, err
	}
	if a.AuthKind == "password" {
		// What the server turned out to be is kept with the mailbox from
		// its first moment (Account.ServerKind).
		kind, err := r.checkLogin(checkCtx, a, req.Password, "the mail server did not accept a new password account")
		if err != nil {
			return Account{}, nil, err
		}
		a.ServerKind = kind
	}

	// The login check above can take seconds; the person may have been
	// switched off meanwhile.
	check := both(r.ownerStillActive(req.LinkerID), req.Check)
	if a.AuthKind == "password" {
		// Sealed before anything is written, and written whole: a key
		// service that cannot seal it leaves no account behind, which a retry
		// would find a duplicate and nothing could give its password.
		created, err := r.repo.createWithPassword(ctx, a, req.LinkerID, req.Key, check, req.Password, req.Beside)
		if err != nil {
			return Account{}, nil, err
		}
		return created, nil, nil
	}

	created, err := r.repo.create(ctx, a, req.LinkerID, req.Key, check, nil, req.Beside)
	if err != nil {
		return Account{}, nil, err
	}

	flow, err := r.StartAuth(ctx, created.ID, req.Flow, req.LinkerID)
	if err != nil {
		// Leave the account in pending_auth rather than deleting it: the
		// person can retry consent without retyping everything, and an
		// account that vanished on a transient failure is worse.
		return created, nil, err
	}
	return created, flow, nil
}

// checkHosts refuses hosts on private networks, early and by name, so the
// answer can say which. The dial-time check is the one that holds; this one
// only makes the refusal readable.
func (r *Registry) checkHosts(ctx context.Context, hosts ...string) error {
	if r.allowPrivate {
		return nil
	}
	for _, host := range hosts {
		if strings.TrimSpace(host) == "" {
			continue
		}
		switch err := netguard.CheckHost(ctx, nil, host); {
		case errors.Is(err, netguard.ErrPrivateAddress):
			return fmt.Errorf("%w: %s", ErrPrivateHost, host)
		case err != nil:
			return fmt.Errorf("%w: %w", ErrUnreachable, err)
		}
	}
	return nil
}

// checkLogin dials the account's IMAP server and logs in with the password,
// through exactly the code that will later sync it, and returns what the
// server is (ServerKindOf), from what it advertised once logged in. said is
// what the log says of a login that did not work, never with the password.
func (r *Registry) checkLogin(ctx context.Context, a Account, password, said string) (string, error) {
	config, err := r.providerConfig(a, provider.Credentials{User: a.LoginUser, Password: password})
	if err != nil {
		return "", err
	}
	mb, err := imapprovider.New(config)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrUnreachable, err)
	}
	session, err := mb.Open(ctx, provider.RoleInteractive)
	if err != nil {
		// The person sees only which of the answers below it was; what the
		// server said is for whoever has to explain it, and of a password's
		// login that is its status and a known code (provider.ServerReply).
		// Never the error: its causes are a dial's and a certificate's,
		// which name the server somebody typed.
		r.log.Warn(said,
			"account", a.ID, "provider", a.ProviderName(), "class", provider.Class(err),
			"server", provider.ServerReply(err))
	}
	switch {
	case errors.Is(err, netguard.ErrPrivateAddress):
		return "", fmt.Errorf("%w: %w", ErrPrivateHost, err)
	case errors.Is(err, provider.ErrNotConnected):
		return "", fmt.Errorf("%w: %w", ErrIMAPOff, err)
	case errors.Is(err, provider.ErrAuthFailed), errors.Is(err, provider.ErrNeedsReauth):
		return "", fmt.Errorf("%w: %w", ErrLoginRefused, err)
	case err != nil:
		return "", fmt.Errorf("%w: %w", ErrUnreachable, err)
	}
	kind := ServerKindOf(session.Caps(), a.IMAPHost)
	//nolint:errcheck // the login worked, which is all this was for
	_ = session.Close()
	return kind, nil
}

// ReplacePassword gives a password mailbox a new password in the place of the
// one it has, once a login with the new one worked: a password nobody proved
// would stop a mailbox that works, or leave a refused one refused. A refused
// login is ErrLoginRefused, one the server answered by saying that IMAP is
// turned off for the account ErrIMAPOff, and one that could not run, the wait
// for the mailbox's interactive connection included, ErrUnreachable; one that
// ctx leaves no time for is not begun, ErrNoTime. None stores anything. check
// runs first in the write that stores the password, under that write's own
// context.
//
// The login takes the place of the engine's interactive connection
// (CheckGrantsIn), as proving a grant does: never a fourth beside a running
// worker's. Only IMAP is asked, as when the mailbox was added.
func (r *Registry) ReplacePassword(ctx context.Context, accountID, password string,
	check func(context.Context, *sql.Tx) error,
) error {
	a, err := r.repo.Get(ctx, accountID)
	if err != nil {
		return err
	}
	if a.UsesOAuth() {
		return ErrNotPassword
	}
	if err := r.provePassword(ctx, a, password); err != nil {
		return err
	}
	return r.savePassword(ctx, a.ID, password, check)
}

// provePassword logs in once with a mailbox's new password, in its
// interactive slot.
func (r *Registry) provePassword(ctx context.Context, a Account, password string) error {
	if err := TimeToProve(ctx); err != nil {
		return err
	}
	checkCtx, cancel := proofContext(ctx)
	defer cancel()
	login := func(ctx context.Context) error {
		// What the server is, the next sync login records (SetServerKind).
		_, err := r.checkLogin(ctx, a, password, "the mail server did not accept a mailbox's new password")
		return err
	}
	r.mu.Lock()
	slot := r.grantSlot
	r.mu.Unlock()
	var err error
	if slot != nil {
		err = slot(checkCtx, a.ID, login)
	} else {
		err = login(checkCtx)
	}
	switch {
	case err == nil, errors.Is(err, ErrLoginRefused), errors.Is(err, ErrIMAPOff), errors.Is(err, ErrPrivateHost),
		errors.Is(err, ErrUnreachable):
		return err
	default:
		// The slot's own answer: the time ran out before the login's turn.
		return fmt.Errorf("%w: %w", ErrUnreachable, err)
	}
}

// lockGrants takes the lock on storing grants and passwords, waiting for
// whoever holds it no longer than ctx lasts: an error is a lock not taken.
// Whoever took it gives it back with a deferred unlockGrants, so that a panic
// leaves it held for nobody.
func (r *Registry) lockGrants(ctx context.Context) error {
	// Asked first: with both ready, select would take either.
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("account: wait to store a grant or a password: %w", err)
	}
	select {
	case r.grants <- struct{}{}:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("account: wait to store a grant or a password: %w", ctx.Err())
	}
}

func (r *Registry) unlockGrants() { <-r.grants }

// savePassword is ReplacePassword's write, under lockGrants. The cached mailbox
// holds the old password: it is dropped before the new one is written and
// again after, as saveGrant does, and only then is anyone told — a worker
// woken before that would log in with the old one again.
func (r *Registry) savePassword(ctx context.Context, accountID, password string,
	check func(context.Context, *sql.Tx) error,
) error {
	if err := r.lockGrants(ctx); err != nil {
		return err
	}
	defer r.unlockGrants()
	r.forget(accountID)
	evs, err := r.repo.replacePassword(ctx, accountID, password, check)
	if err != nil {
		return err
	}
	r.forget(accountID)
	r.repo.committed(evs, accountID)
	return nil
}

// StartAuth begins or restarts consent for an account.
//
// A new attempt replaces whatever attempt the account had, once it is under
// way: its listener or poll is stopped and its pending row dropped, so exactly
// one flow at a time decides where the account stands, and one that could not
// start leaves the other as it was. An account that failed or lost its grant
// waits for the new one from the write that saves it (openFlow). owner is who
// is starting it — empty for an instance key — and is the only caller the
// redirect will be accepted from.
func (r *Registry) StartAuth(ctx context.Context, accountID string, kind FlowKind, owner string) (*AuthFlow, error) {
	a, err := r.repo.Get(ctx, accountID)
	if err != nil {
		return nil, err
	}
	if !a.UsesOAuth() {
		return nil, fmt.Errorf("%w: %s authenticates with a password", ErrNotOAuth, a.Email)
	}
	// Before anybody is sent to the provider: a grant that could go nowhere
	// is not asked for.
	if err := a.checkServers(); err != nil {
		return nil, err
	}
	if kind == "" {
		kind = FlowLoopback
	}

	state, err := randomState()
	if err != nil {
		return nil, err
	}

	var flow *AuthFlow
	switch kind {
	case FlowDevice:
		flow, err = r.startDeviceFlow(ctx, a, state, owner)
	case FlowWeb:
		flow, err = r.startWebFlow(ctx, a, state, owner)
	case FlowLoopback, FlowPasted:
		flow, err = r.startBrowserFlow(ctx, a, kind, state, owner)
	default:
		err = fmt.Errorf("%w: unknown flow %q", ErrFlowUnavailable, kind)
	}
	if err != nil {
		return nil, err
	}
	return flow, nil
}

// startWebFlow sends the browser to the provider with the console's web
// client, and back to the console. Nothing waits for it here: the console
// posts the redirect to the callback endpoint, with its own credential.
func (r *Registry) startWebFlow(ctx context.Context, a Account, state, owner string) (*AuthFlow, error) {
	if !r.Availability(a.Provider).Web {
		return nil, fmt.Errorf("%w: the web flow for %s needs a web client and MAIL_PUBLIC_URL", ErrFlowUnavailable, a.Provider)
	}
	redirect := r.publicURL + webRedirectPath
	config, err := r.clientConfig(a, ClientWeb, redirect)
	if err != nil {
		return nil, err
	}
	flow, err := startAuthCode(a.Provider, config, state, a.Email, false)
	if err != nil {
		return nil, err
	}
	flow.AccountID = a.ID
	flow.Kind = FlowWeb
	flow.ExpiresAt = r.repo.now().Add(flowTTL)

	if err := r.open(ctx, PendingFlow{
		State: state, AccountID: a.ID, OwnerUserID: owner, Flow: FlowWeb, Verifier: flow.Verifier,
		RedirectURI: redirect, ExpiresAt: flow.ExpiresAt,
	}); err != nil {
		return nil, err
	}
	return flow, nil
}

func (r *Registry) startBrowserFlow(ctx context.Context, a Account, kind FlowKind, state, owner string) (*AuthFlow, error) {
	// A real listener in both cases. The two flows differ only in how the
	// caller waits: with a browser on this machine the redirect arrives here
	// and the flow finishes by itself; with a browser elsewhere the
	// connection fails, the address bar holds the code, and the person pastes
	// it back. Inventing a redirect nothing listens on would give the
	// provider a URI with no port, which Google rejects.
	listener, err := listenLoopback(a.Provider, "/oauth/callback", state, r.log)
	if err != nil {
		return nil, err
	}
	redirect := listener.RedirectURI()

	config, err := r.clientConfig(a, ClientInstalled, redirect)
	if err != nil {
		r.closeLoopback(listener)
		return nil, err
	}
	flow, err := startAuthCode(a.Provider, config, state, a.Email, false)
	if err != nil {
		r.closeLoopback(listener)
		return nil, err
	}
	flow.AccountID = a.ID
	flow.Kind = kind
	flow.ExpiresAt = r.repo.now().Add(flowTTL)

	if err := r.open(ctx, PendingFlow{
		State: state, AccountID: a.ID, OwnerUserID: owner, Flow: kind, Verifier: flow.Verifier,
		RedirectURI: redirect, ExpiresAt: flow.ExpiresAt,
	}); err != nil {
		r.closeLoopback(listener)
		return nil, err
	}

	// Outlives this request: the person still has to sign in.
	//nolint:contextcheck // bounded by the flow's own deadline, not the request's
	r.launch(a.ID, state, flowTTL, func(ctx context.Context) {
		r.awaitLoopback(ctx, a.ID, state, listener)
	})
	return flow, nil
}

// awaitLoopback completes a browser flow when its redirect arrives.
//
// A redirect with somebody else's state never reaches here: the listener
// answers it itself and keeps waiting. What does arrive is this flow's
// answer, whatever it is, and every way it can end is written to the
// account, because nobody is waiting on this goroutine to hear it: the
// person is looking at a browser tab, and the console at the account.
func (r *Registry) awaitLoopback(ctx context.Context, accountID, state string, listener *loopbackServer) {
	// Close makes its own bounded shutdown context: this one may be spent.
	//nolint:errcheck,contextcheck // the flow is over either way
	defer func() { _ = listener.Close() }()

	result, err := listener.Wait(ctx)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			//nolint:contextcheck // the flow's context is spent; recording the expiry needs its own
			r.expire(accountID, state)
		}
		// Cancelled: the account was removed, consent was restarted, or the
		// daemon is stopping. None of those is the attempt failing.
		return
	}

	// The person has answered. From here the flow's own deadline no longer
	// applies — an exchange that straddles it must not be cut off and then
	// reported as an expiry — and neither does a cancellation: the code is
	// single-use, and throwing it away halfway through storing the grant
	// would cost the person their consent.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), finishTimeout)
	defer cancel()
	pending, err := r.take(ctx, state)
	switch {
	case errors.Is(err, ErrNotFound):
		// Finished or replaced another way — a pasted redirect, a restart —
		// while this tab was on its way back.
		result.outcome <- err
		return
	case err != nil:
		r.fail(ctx, accountID, state, err)
		result.outcome <- err
		return
	}
	if result.err != nil {
		r.fail(ctx, accountID, state, result.err)
		result.outcome <- result.err
		return
	}
	_, err = r.finish(ctx, pending, result.redirect)
	result.outcome <- err
}

func (r *Registry) startDeviceFlow(ctx context.Context, a Account, state, owner string) (*AuthFlow, error) {
	if !r.Availability(a.Provider).Device {
		return nil, fmt.Errorf("%w: the device-code flow is not available for %s here "+
			"(Microsoft only, and only with MAIL_MICROSOFT_DEVICE_CODE=true)", ErrFlowUnavailable, a.Provider)
	}
	config, err := r.clientConfig(a, ClientInstalled, "")
	if err != nil {
		return nil, err
	}
	flow, err := startDevice(ctx, config)
	if err != nil {
		return nil, err
	}
	flow.AccountID = a.ID
	flow.Kind = FlowDevice
	flow.State = state
	// A provider's expiry is on the real clock — oauth2 counts expires_in
	// from time.Now, and polls until then — so the wait is measured on it.
	wait := flowTTL
	if flow.ExpiresAt.IsZero() {
		flow.ExpiresAt = r.repo.now().Add(flowTTL)
	} else {
		wait = time.Until(flow.ExpiresAt)
	}

	if err := r.open(ctx, PendingFlow{
		State: state, AccountID: a.ID, OwnerUserID: owner, Flow: FlowDevice,
		DeviceCode: flow.DeviceCode, ExpiresAt: flow.ExpiresAt,
	}); err != nil {
		return nil, err
	}
	// Outlives this request: the person is typing a code on another device.
	//nolint:contextcheck // bounded by the device code's own expiry, not the request's
	r.launch(a.ID, state, wait, func(ctx context.Context) {
		r.awaitDevice(ctx, a.ID, state, config, flow)
	})
	return flow, nil
}

// awaitDevice polls until the person approves on the other device, and
// records every other ending too.
func (r *Registry) awaitDevice(ctx context.Context, accountID, state string, config *oauth2.Config, flow *AuthFlow) {
	token, err := pollDevice(ctx, config, flow)
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		//nolint:contextcheck // the flow's context is spent; recording the expiry needs its own
		r.expire(accountID, state)
		return
	case errors.Is(err, context.Canceled):
		return
	}
	// As for a loopback redirect: the answer is in, and recording it — the
	// grant proved against the mailbox, then stored — must not depend on the
	// poll's deadline.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), finishTimeout)
	defer cancel()
	if err != nil {
		// Declined, expired at the provider, or refused: the attempt is
		// over either way, and its row goes with it.
		if _, takeErr := r.take(ctx, state); errors.Is(takeErr, ErrNotFound) {
			return
		}
		r.fail(ctx, accountID, state, err)
		return
	}
	pending, err := r.take(ctx, state)
	if err != nil && !errors.Is(err, ErrFlowExpired) {
		// Replaced or removed while the person was approving: this grant
		// belongs to an attempt nobody is waiting for any more.
		return
	}
	a, err := r.repo.Get(ctx, pending.AccountID)
	if err != nil {
		r.fail(ctx, accountID, state, err)
		return
	}
	if token, err = r.checkGrant(ctx, a, config, token); err != nil {
		r.fail(ctx, accountID, state, err)
		return
	}
	if err := r.storeGrant(ctx, a, token, ClientInstalled, pending.OwnerUserID); err != nil {
		r.fail(ctx, accountID, state, err)
	}
}

// errPanicked is an attempt a panic of this side ended, which the log says by
// its type and stack (obs.Panicked).
var errPanicked = errors.New("account: the attempt ended in a panic")

// launch runs an attempt the daemon completes by itself, on a context of the
// daemon's that ends after wait, and registers it so it can be stopped.
//
// An attempt that is no longer the account's newest — another was opened
// since it was, or it ended with whoever started it — registers nothing: it is
// run once with its context already over, which closes its listener, so that
// the newer one's stays the only one. open stopped whatever the account had
// before this one.
//
// wait is a span, not the instant the flow's row expires at: that instant is
// on the registry's clock, which a test may hold still, and a deadline read
// off a clock held in the past is one the real clock passed long ago — every
// attempt would expire the moment it started.
func (r *Registry) launch(accountID, state string, wait time.Duration, run func(context.Context)) {
	ctx, cancel := context.WithTimeout(r.baseCtx, wait)
	w := &waiter{state: state, cancel: cancel, done: make(chan struct{})}

	r.mu.Lock()
	newest := r.newest[accountID].state == state
	if newest {
		r.waiting[accountID] = w
	}
	r.mu.Unlock()
	if !newest {
		cancel()
		run(ctx)
		return
	}

	go func() {
		defer func() {
			cancel()
			r.mu.Lock()
			if r.waiting[accountID] == w {
				delete(r.waiting, accountID)
			}
			r.mu.Unlock()
			close(w.done)
		}()
		defer func() {
			if p := recover(); p != nil {
				obs.Panicked(r.log, "an authorization panicked", p, "account", accountID)
				r.fail(ctx, accountID, state, errPanicked)
			}
		}()
		run(ctx)
	}()
}

// stopWaiting ends the attempt an account's daemon-side flow is running, and
// waits for its listener to close, so that once an account is removed nothing
// is left answering on its behalf. Nor is anything started for an attempt
// opened before the removal and not launched yet.
func (r *Registry) stopWaiting(accountID string) {
	r.mu.Lock()
	delete(r.newest, accountID)
	w := r.waiting[accountID]
	delete(r.waiting, accountID)
	r.mu.Unlock()
	w.stop()
}

// stopDropped stops what runs for attempts dropped with whoever started them,
// one not launched yet included, and stops none started since.
func (r *Registry) stopDropped(dropped []store.Attempt) {
	for _, a := range dropped {
		r.mu.Lock()
		if r.newest[a.AccountID].state == a.State {
			delete(r.newest, a.AccountID)
		}
		r.mu.Unlock()
		r.stopAttempt(a.AccountID, a.State)
	}
}

// stopAttempt stops what the daemon runs for one attempt: if the account has
// moved on to a newer one meanwhile, that one is somebody else's and keeps
// running.
func (r *Registry) stopAttempt(accountID, state string) {
	r.mu.Lock()
	w := r.waiting[accountID]
	if w == nil || w.state != state {
		r.mu.Unlock()
		return
	}
	delete(r.waiting, accountID)
	r.mu.Unlock()
	w.stop()
}

// stop cancels the attempt and waits, a bounded while, for its listener to
// close.
func (w *waiter) stop() {
	if w == nil {
		return
	}
	w.cancel()
	select {
	case <-w.done:
	case <-time.After(stopWait):
	}
}

// open saves a new attempt in the place of any the account had, and from then
// on only this one's failure is the account's (fail). What the daemon ran for
// the one before is stopped: in the step that makes this one the newest, so
// it is always an older attempt's, whoever else starts one at the same moment.
func (r *Registry) open(ctx context.Context, f PendingFlow) error {
	previous, evs, err := r.openNewest(ctx, f)
	if err != nil {
		return err
	}
	if len(evs) > 0 {
		r.repo.committed(evs, f.AccountID)
	}
	previous.stop()
	return nil
}

func (r *Registry) openNewest(ctx context.Context, f PendingFlow) (previous *waiter, evs []events.Event, err error) {
	r.attemptMu.Lock()
	defer r.attemptMu.Unlock()
	if evs, err = r.repo.openFlow(ctx, f); err != nil {
		return nil, nil, err
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.newest[f.AccountID] = newestAttempt{state: f.State}
	previous = r.waiting[f.AccountID]
	delete(r.waiting, f.AccountID)
	return previous, evs, nil
}

// take takes an attempt to finish it, or to record how it ended
// (Repository.TakeFlow), and notes that this daemon did.
func (r *Registry) take(ctx context.Context, state string) (PendingFlow, error) {
	return r.repo.takeFlow(ctx, state, nil, r.noteTaken)
}

// takeOwned is take for the caller who started the attempt
// (Repository.TakeOwnedFlow).
func (r *Registry) takeOwned(ctx context.Context, state, owner string) (PendingFlow, error) {
	return r.repo.takeFlow(ctx, state, &owner, r.noteTaken)
}

// noteTaken notes, inside the write that takes an attempt, that it is this
// daemon's to finish: from the commit on its row is gone, and only this says
// that it will still say how it ended (fail).
func (r *Registry) noteTaken(f PendingFlow) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.newest[f.AccountID].state == f.State {
		r.newest[f.AccountID] = newestAttempt{state: f.State, taken: true}
	}
}

// PendingFlow reads a flow for the caller completing it, without consuming
// it, so the caller's other permissions can be checked against the account
// before anything is exchanged. A flow somebody else started is not found.
func (r *Registry) PendingFlow(ctx context.Context, state, owner string) (PendingFlow, error) {
	pending, err := r.repo.OwnedFlow(ctx, state, owner)
	if errors.Is(err, ErrFlowExpired) {
		// Expired is final: take it, so the account says so.
		if _, takeErr := r.takeOwned(ctx, state, owner); !errors.Is(takeErr, ErrNotFound) {
			r.fail(ctx, pending.AccountID, pending.State, err)
		}
	}
	return pending, err
}

// CompleteFlow finishes a flow from the address its browser landed on, for
// the caller who started it — the console's /oauth/return page, or somebody
// pasting what the address bar ended on.
//
// The owner is matched in the same statement that consumes the row, before
// any code is exchanged. A redirect from a flow someone else started is not
// found and leaves the flow untouched, which is the whole defence against a
// consent link sent to a victim: their approval cannot be redeemed by anyone
// but the person the flow belongs to.
func (r *Registry) CompleteFlow(ctx context.Context, rd Redirect, owner string) (Account, error) {
	if rd.State == "" {
		return Account{}, fmt.Errorf("%w: it carries no state parameter; paste the whole address", ErrBadRedirect)
	}
	pending, err := r.takeOwned(ctx, rd.State, owner)
	switch {
	case errors.Is(err, ErrFlowExpired):
		r.fail(ctx, pending.AccountID, pending.State, err)
		return Account{}, err
	case err != nil:
		return Account{}, err
	}
	// A pasted flow also has a listener waiting in case the browser was on
	// this machine after all. The row is gone, so it could do nothing now;
	// stopping it just returns the port. Its own alone: another attempt may
	// have started since the row was taken, and its listener is what will
	// finish it.
	r.stopAttempt(pending.AccountID, pending.State)

	// Detached from the request: the consent has happened and the code is
	// single-use, so a caller that stops waiting must not be able to throw
	// the grant away halfway through storing it.
	finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), finishTimeout)
	defer cancel()
	return r.finish(finishCtx, pending, rd)
}

// finish ends a flow whose row has been taken: a refusal is recorded against
// the account, a code is exchanged for a grant with the client the flow ran
// under.
func (r *Registry) finish(ctx context.Context, pending PendingFlow, rd Redirect) (Account, error) {
	if rd.Error != "" {
		err := rd.refusal()
		r.fail(ctx, pending.AccountID, pending.State, err)
		return Account{}, err
	}
	a, err := r.repo.Get(ctx, pending.AccountID)
	if err != nil {
		r.fail(ctx, pending.AccountID, pending.State, err)
		return Account{}, err
	}
	client := pending.Flow.client()
	config, err := r.clientConfig(a, client, pending.RedirectURI)
	if err != nil {
		r.fail(ctx, a.ID, pending.State, err)
		return Account{}, err
	}
	token, err := exchange(ctx, config, rd.Code, pending.Verifier)
	r.hearExchange(a.Provider, client, err)
	if err != nil {
		r.fail(ctx, a.ID, pending.State, err)
		return Account{}, err
	}
	token, err = r.checkGrant(ctx, a, config, token)
	if err != nil {
		r.fail(ctx, a.ID, pending.State, err)
		return Account{}, err
	}
	if err := r.storeGrant(ctx, a, token, client, pending.OwnerUserID); err != nil {
		r.fail(ctx, a.ID, pending.State, err)
		return Account{}, err
	}
	return r.granted(ctx, a, client)
}

// granted reads an account back once its new grant is stored. The grant is
// there whatever the read does, so a read that fails, but for an account
// removed meanwhile, answers a as the write left it: active, for no reason
// but its grant, which client issued. Under a time of its own: the finish may
// have spent its whole time by now.
func (r *Registry) granted(ctx context.Context, a Account, client string) (Account, error) {
	readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), persistTimeout)
	defer cancel()
	stored, err := r.repo.Get(readCtx, a.ID)
	if err == nil || errors.Is(err, ErrNotFound) {
		return stored, err
	}
	r.log.Warn("an authorization was stored, but reading its account back failed", "account", a.ID, "err", err)
	a.State, a.StateReason, a.OAuthClient, a.Connected = StateActive, "", client, true
	return a, nil
}

// grantCheckTimeout bounds proving a new grant opens its mailbox: dialing,
// authenticating, and one refresh and retry if the first token is refused. And
// proving a password does: resolving its hosts, dialing and logging in once.
const grantCheckTimeout = 30 * time.Second

// finishTimeout bounds everything after a consent is answered, detached from
// whoever is waiting: exchanging the code, the grant check, and storing the
// grant, for which the check always leaves persistTimeout; for a link at the
// provider, also reading its address and creating its mailbox, bounded from
// its take. The callback route gives its caller 70 s, a link's checks before
// its code is taken (20 s at most), its take (LinkTakeTimeout) and this, and
// the loopback page waits a little longer than this, so both hear how it
// ended.
const finishTimeout = grantCheckTimeout + persistTimeout

// FinishTimeout is finishTimeout for the callers that bound what they do
// around a finish: a link at the provider's step-up must still be fresh once
// its finish is over (auth.Users.RequireStepUpFor), and the callback route
// waits for it.
const FinishTimeout = finishTimeout

// checkGrant proves a new grant opens the mailbox it was given for, before
// the account is called connected, and returns the token to store — which a
// refresh during the check may have replaced.
//
// A token endpoint that issues a grant says nothing about whether the mail
// server will take it. The person may have picked another account on the
// provider's page than the address typed here — the token is then someone
// else's, and XOAUTH2 names the typed address — or the mailbox may not take
// OAuth at all (IMAP turned off for it); either way the grant refreshes
// happily forever and every login fails. So the check logs in once, through
// exactly the code that will later sync the account, as the address the
// account will log in as.
//
// Only a login that worked stores the grant. A refusal fails the consent:
// ErrMailboxRefused, and nothing is stored — an unusable grant kept around
// would only make the account look connected. Anything else, a server that
// is down or slow or throttling, proves nothing either way, and nothing is
// stored either: ErrGrantUnproved, and the consent is started again once
// the server answers. A grant kept without its proof could be for another
// mailbox than the one it replaces, and a re-authorization would swap a
// working grant for it, for everyone who uses the mailbox, with nothing to
// show until the next login. The account keeps whatever grant it had. Either
// way the log says why.
//
// ctx is already detached from the request: the code has been spent. The
// check leaves the time the grant still needs to be stored.
func (r *Registry) checkGrant(ctx context.Context, a Account, config *oauth2.Config, token *oauth2.Token) (*oauth2.Token, error) {
	return r.proveGrant(ctx, a, config, token, "account", a.ID)
}

// proofContext bounds proving a new grant or a new password: by
// grantCheckTimeout, and always leaving persistTimeout of ctx's own time to
// store it.
func proofContext(ctx context.Context) (context.Context, context.CancelFunc) {
	deadline := time.Now().Add(grantCheckTimeout)
	if outer, ok := ctx.Deadline(); ok && outer.Add(-persistTimeout).Before(deadline) {
		deadline = outer.Add(-persistTimeout)
	}
	return context.WithDeadline(ctx, deadline)
}

// leastLogin is the least time a password's login is begun with: a connection,
// its handshake and a login at a server far away. Past it a login would be cut
// short here and told as a server that did not answer.
const leastLogin = 3 * time.Second

// TimeToProve refuses, as ErrNoTime, a context whose deadline leaves less than
// leastLogin beside what storing a proved password needs (proofContext). A
// caller who counts tries, or says whether anything was begun, asks before it
// starts; Add and ReplacePassword ask again.
func TimeToProve(ctx context.Context) error {
	if deadline, ok := ctx.Deadline(); ok && time.Until(deadline) < persistTimeout+leastLogin {
		return ErrNoTime
	}
	return nil
}

// proveGrant is checkGrant logging what it proves for as subject and id: an
// account, or a link at the provider (links.go), whose mailbox does not
// exist until the grant is proved, and whose account id would name nothing.
func (r *Registry) proveGrant(ctx context.Context, a Account, config *oauth2.Config, token *oauth2.Token,
	subject, id string,
) (*oauth2.Token, error) {
	checkCtx, cancel := proofContext(ctx)
	defer cancel()

	held := &heldGrant{token: token}
	// Built on the check's context, and gone with it: nothing keeps this
	// source once the check is over.
	source := newTokenSource(checkCtx, a.ID, config, token, held)
	check := func(ctx context.Context) error {
		return r.openOnce(ctx, a, provider.Credentials{User: a.LoginUser, Tokens: source})
	}
	r.mu.Lock()
	slot := r.grantSlot
	r.mu.Unlock()
	var err error
	if slot != nil {
		err = slot(checkCtx, a.ID, check)
	} else {
		err = check(checkCtx)
	}
	switch {
	case err == nil:
		return held.latest(), nil
	case errors.Is(err, provider.ErrNeedsReauth), errors.Is(err, provider.ErrAuthFailed),
		errors.Is(err, provider.ErrNotConnected):
		r.log.Warn("the mail server refused a new authorization; nothing is stored",
			subject, id, "provider", a.ProviderName(), "class", provider.Class(err),
			"err", err, "server", provider.ServerReply(err))
		return nil, fmt.Errorf("%w: %w", ErrMailboxRefused, err)
	default:
		r.log.Warn("could not prove a new authorization opens the mailbox; nothing is stored",
			subject, id, "provider", a.ProviderName(), "class", provider.Class(err),
			"err", err, "server", provider.ServerReply(err))
		return nil, fmt.Errorf("%w: %w", ErrGrantUnproved, err)
	}
}

// openOnce opens one interactive session with some credentials and closes it.
func (r *Registry) openOnce(ctx context.Context, a Account, creds provider.Credentials) error {
	config, err := r.providerConfig(a, creds)
	if err != nil {
		return err
	}
	mb, err := imapprovider.New(config)
	if err != nil {
		return err
	}
	session, err := mb.Open(ctx, provider.RoleInteractive)
	if err != nil {
		return err
	}
	//nolint:errcheck // the login worked, which is all this was for
	_ = session.Close()
	return nil
}

// heldGrant is where a grant under check keeps a token refreshed meanwhile:
// in memory, until the check decides whether it is stored at all. A dead
// grant found by the refresh is the check's refusal to report, not a state
// to write on an account that may still have a working grant of its own.
type heldGrant struct {
	mu    sync.Mutex
	token *oauth2.Token
}

var _ TokenStore = (*heldGrant)(nil)

func (h *heldGrant) SaveToken(_ context.Context, _ string, token *oauth2.Token) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.token = token
	return nil
}

func (h *heldGrant) MarkNeedsReauth(context.Context, string, string) error { return nil }

func (h *heldGrant) latest() *oauth2.Token {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.token
}

// expire records an attempt that ran out of time, if it is still the
// account's attempt: whoever takes the expired row — this, the sweeper, a
// late callback — is the one that records it.
func (r *Registry) expire(accountID, state string) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.baseCtx), persistTimeout)
	defer cancel()
	if _, err := r.take(ctx, state); errors.Is(err, ErrNotFound) {
		return
	}
	r.fail(ctx, accountID, state, fmt.Errorf("%w before consent was given", ErrFlowExpired))
}

// SweepFlows removes expired consent attempts and records each as failed,
// and records as failed the links at the provider that ended without an
// answer, each forgotten linkKeptAfter past its expiry (links.go).
func (r *Registry) SweepFlows(ctx context.Context) error {
	expired, err := r.repo.sweepFlows(ctx)
	if err == nil {
		for _, a := range expired {
			r.fail(ctx, a.AccountID, a.State, ErrFlowExpired)
		}
	}
	return errors.Join(err, r.repo.sweepLinks(ctx))
}

// EndInterruptedAttempts records as expired the consent attempts a daemon
// that stopped in the middle of finishing them left behind: accounts that
// connected before and still wait for an authorization no attempt is open
// for, which nothing would ever move again. Once, at the start, before
// anything can start an attempt or finish one.
func (r *Registry) EndInterruptedAttempts(ctx context.Context) error {
	ended, err := r.repo.endInterruptedAttempts(ctx)
	if err != nil {
		return err
	}
	for _, id := range ended {
		r.log.Warn("an authorization was interrupted when the server stopped; it has to be started again",
			"account", id, "reason", ReasonExpired)
	}
	return nil
}

// fail records that the attempt with state failed, on an account that was
// waiting for it. Only pending_auth moves: an account that works keeps working
// when a re-consent is declined, and one that already failed keeps its first
// reason. Nor does one whose authorization somebody started again while this
// attempt was finishing: the newer one, finishing too or still open, is the
// one that says how it ended (Repository.failAttempt). A newer one that went
// with whoever started it says nothing, and hides nothing: this failure is
// then the account's.
// A cancellation is not a failure — the attempt was replaced or removed on
// purpose — and is not recorded.
func (r *Registry) fail(ctx context.Context, accountID, state string, cause error) {
	if errors.Is(cause, context.Canceled) {
		return
	}
	// Detached: the account's state has changed whether or not the request
	// that noticed is still around to hear about it.
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), persistTimeout)
	defer cancel()
	reason := failureReason(cause)
	moved, err := r.repo.failAttempt(writeCtx, accountID, reason, func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		// With none known, the attempt is from before the daemon started, and
		// nobody has started another since, or the newer one was dropped. One
		// that is newer and was not taken here has no row either, which this
		// write read: it was dropped too.
		newest, known := r.newest[accountID]
		return !known || newest.state == state || !newest.taken
	})
	if err != nil {
		r.log.Error("recording a failed authorization failed", "account", accountID, "err", err)
		return
	}
	if moved {
		r.log.Warn("authorization failed", "account", accountID, "reason", reason, "err", cause)
	}
}

// storeGrant stores what a consent produced for a, unless owner — who
// started it — has been disabled or deleted since, or no longer manages the
// account; and, once that write committed, tells OnFirstGrant's hook when
// the grant was the mailbox's first credential.
func (r *Registry) storeGrant(ctx context.Context, a Account, token *oauth2.Token, client, owner string) error {
	first, err := r.saveGrant(ctx, a.ID, token, client, owner)
	if err != nil {
		return err
	}
	if !first {
		return nil
	}
	r.mu.Lock()
	tell := r.firstGrant
	r.mu.Unlock()
	if tell != nil {
		tell(ctx, a, owner)
	}
	return nil
}

// saveGrant is storeGrant's write, under lockGrants: whether it stored the
// mailbox's first credential.
func (r *Registry) saveGrant(ctx context.Context, accountID string, token *oauth2.Token, client, owner string) (bool, error) {
	if err := r.lockGrants(ctx); err != nil {
		return false, err
	}
	defer r.unlockGrants()
	// The cached mailbox, if any, holds a token source built around the old
	// token — and possibly the old client. It is dropped before the new
	// grant is written, so a connection still opening with the old one
	// cannot write a refreshed token over it, and again after, so the next
	// use picks up both.
	r.forget(accountID)
	first, err := r.repo.saveGrant(ctx, accountID, token, client,
		both(r.ownerStillActive(owner), r.flowStillAllowed(accountID, owner)))
	if err != nil {
		return false, err
	}
	r.forget(accountID)
	return first, nil
}

// Mailbox returns the provider mailbox for an account, building it once.
// It builds one only through Get, so a removed account gets none
// (ErrNotFound): every IMAP and SMTP connection and every token refresh
// starts here, and none reaches a removed mailbox. One built before the
// removal is dropped with the rest of what is cached for it (forget), and
// one being built while it was is built again, never cached: a removal
// commits before its forget, so the second build's Get finds nothing.
func (r *Registry) Mailbox(ctx context.Context, accountID string) (provider.Mailbox, error) {
	for {
		r.mu.Lock()
		if mb, ok := r.mailboxes[accountID]; ok {
			r.mu.Unlock()
			return mb, nil
		}
		forgets := r.forgets
		r.mu.Unlock()

		mb, err := r.build(ctx, accountID)
		if err != nil {
			return nil, err
		}

		r.mu.Lock()
		// Another goroutine may have built one meanwhile; one mailbox per
		// account keeps the connection budget meaningful.
		if existing, ok := r.mailboxes[accountID]; ok {
			r.mu.Unlock()
			return existing, nil
		}
		if r.forgets == forgets {
			r.mailboxes[accountID] = mb
			r.mu.Unlock()
			return mb, nil
		}
		r.mu.Unlock()
		// Something cached was let go of while this one was being built —
		// this account's, removed or given a new grant (which also retired
		// the token source it was built on), or another's: it is built
		// again from what the database says now.
		//nolint:errcheck // a mailbox never opened, nothing to report
		_ = mb.Close()
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
}

// build builds an account's provider mailbox from what the database says
// now. An account Get does not find, removed or deleted, gets none, and
// nothing is kept for it: a token source a build registered for it after it
// was let go of is let go of too.
func (r *Registry) build(ctx context.Context, accountID string) (provider.Mailbox, error) {
	a, err := r.repo.Get(ctx, accountID)
	if errors.Is(err, ErrNotFound) {
		r.forget(accountID)
	}
	if err != nil {
		return nil, err
	}
	if a.State == StateNeedsReauth {
		return nil, fmt.Errorf("%w: %s", provider.ErrNeedsReauth, a.StateReason)
	}

	// Before its grant is opened, let alone refreshed.
	if err := a.checkServers(); err != nil {
		return nil, err
	}
	creds, err := r.credentials(ctx, a)
	if err != nil {
		return nil, err
	}
	config, err := r.providerConfig(a, creds)
	if err != nil {
		return nil, err
	}
	imapMailbox, err := imapprovider.New(config)
	if err != nil {
		return nil, err
	}
	if a.UsesOAuth() {
		return &guardedMailbox{Mailbox: imapMailbox, registry: r, accountID: a.ID}, nil
	}
	return imapMailbox, nil
}

// guardedMailbox is an OAuth account's mailbox, which notices when its grant
// stops working.
//
// The token source records a refresh token that died at the identity
// provider. It cannot see the other way a grant dies: the token refreshes
// fine and the mail server refuses it, a freshly refreshed one included.
// Only the mailbox sees that, and without this the account would stay active
// while every use of it failed — with the console offering nothing to fix
// it.
//
// The IMAP server's refusal, not the submission server's: a Microsoft 365
// mailbox with SMTP AUTH turned off refuses every token at submission while
// IMAP takes the same grant, and parking the account there would take its
// reading away each time its owner tried to send. A send the submission
// server refuses fails on its own; the account's state stays IMAP's to say.
type guardedMailbox struct {
	provider.Mailbox
	registry  *Registry
	accountID string
}

func (m *guardedMailbox) Open(ctx context.Context, role provider.Role) (provider.Session, error) {
	session, err := m.Mailbox.Open(ctx, role)
	if err != nil && errors.Is(err, provider.ErrNeedsReauth) {
		m.registry.grantRefused(ctx, m, err)
	}
	return session, err
}

// grantRefused moves an active account whose grant the mail server refused to
// needs_reauth, so the only thing that can fix it — the person consenting
// again — is what the account asks for. Only active moves: an account the
// token source already marked keeps the reason it was given.
//
// And only while m is still the account's mailbox. A consent stored while
// this refusal was on its way replaced the grant m was built on and dropped
// m; the refusal is about a grant that is no longer there.
func (r *Registry) grantRefused(ctx context.Context, m *guardedMailbox, cause error) {
	accountID := m.accountID
	// Waited for without the caller's context, as the write below is made
	// without it: a refusal noticed is recorded whoever has left since, and
	// only after whatever is being stored now was.
	r.grants <- struct{}{}
	defer r.unlockGrants()
	r.mu.Lock()
	current := r.mailboxes[accountID] == provider.Mailbox(m)
	r.mu.Unlock()
	if !current {
		r.log.Warn("the mail server refused an authorization the account no longer uses",
			"account", accountID, "provider", string(m.Kind()), "class", provider.Class(cause),
			"err", cause, "server", provider.ServerReply(cause))
		return
	}
	// Detached: the account's state has changed whether or not the caller
	// that noticed is still waiting.
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), persistTimeout)
	defer cancel()
	moved, err := r.repo.Transition(writeCtx, accountID, []State{StateActive}, StateNeedsReauth, ReasonTokenRejected)
	if err != nil {
		r.log.Error("recording a refused authorization failed", "account", accountID, "err", err)
		return
	}
	if moved {
		r.log.Warn("the mail server refused the account's authorization; it needs consent again",
			"account", accountID, "provider", string(m.Kind()), "class", provider.Class(cause),
			"err", cause, "server", provider.ServerReply(cause))
		// The token source is spent; the next consent builds a new one.
		r.forget(accountID)
	}
}

// checkServers refuses a mailbox that signs in with a grant and names a
// server that is not its provider's.
//
// Whoever authorizes a mailbox is not always who linked it: a team's owners
// and admins may, and what they consent to at the provider opens their mail.
// Its servers were named once, by the linker, so a grant follows the
// provider's names and never the row's. A password goes where the person who
// typed it said.
func (a Account) checkServers() error {
	if a.UsesOAuth() && !a.onProvidersServers() {
		return ErrNotProvidersServer
	}
	return nil
}

func (a Account) onProvidersServers() bool {
	return provider.OwnHost(a.Provider, a.IMAPHost) && provider.OwnHost(a.Provider, a.SMTPHost)
}

// providerConfig is how to reach an account's servers with some credentials.
// Every connection, IMAP and SMTP, is dialled from one, so this is where a
// grant is kept from a server that is not its provider's, whatever the row
// says and whenever it was written.
func (r *Registry) providerConfig(a Account, creds provider.Credentials) (provider.Config, error) {
	if creds.UsesOAuth() && !a.onProvidersServers() {
		return provider.Config{}, ErrNotProvidersServer
	}
	imapHost, imapPort := r.dialled(a.IMAPHost, a.IMAPPort)
	smtpHost, smtpPort := r.dialled(a.SMTPHost, a.SMTPPort)
	return provider.Config{
		Kind:              a.Provider,
		IMAPAddr:          Account{IMAPHost: imapHost, IMAPPort: imapPort}.IMAPAddr(),
		SMTPHost:          smtpHost,
		SMTPPort:          smtpPort,
		SMTPImplicitTLS:   a.SMTPTLS == "implicit",
		SMTPHelo:          r.heloName(),
		Credentials:       creds,
		Whose:             a.WorkspaceID,
		SpoolDir:          r.spoolDir,
		DebugWriter:       r.debug,
		Log:               r.log.With("account", a.ID),
		AllowInsecureAuth: r.insecure,
		DialControl:       r.dialControl(),
	}, nil
}

// dialled is where a server is dialled: where the row says, but in a test
// that stands another in for it (RegistryOptions.RedirectIMAP).
func (r *Registry) dialled(host string, port int) (string, int) {
	to, ok := r.redirect[fmt.Sprintf("%s:%d", host, port)]
	if !ok {
		to = r.redirect[host+":*"]
	}
	toHost, toPort, ok := strings.Cut(to, ":")
	if !ok {
		return host, port
	}
	if at, err := strconv.Atoi(toPort); err == nil {
		port = at
	}
	return toHost, port
}

// heloName is the host of the deployment's public URL, the name SMTP
// submissions introduce themselves with; empty without one.
func (r *Registry) heloName() string {
	u, err := url.Parse(r.publicURL)
	if err != nil || u.Hostname() == "" || net.ParseIP(u.Hostname()) != nil {
		return ""
	}
	return u.Hostname()
}

// dialControl is the address check every IMAP and SMTP connection runs, or
// nil when the deployment allows private hosts.
func (r *Registry) dialControl() func(network, address string, c syscall.RawConn) error {
	if r.allowPrivate {
		return nil
	}
	return netguard.Control
}

func (r *Registry) credentials(ctx context.Context, a Account) (provider.Credentials, error) {
	if !a.UsesOAuth() {
		password, err := r.repo.Password(ctx, a.ID)
		if err != nil {
			return provider.Credentials{}, err
		}
		return provider.Credentials{User: a.LoginUser, Password: password}, nil
	}

	token, err := r.repo.Token(ctx, a.ID)
	if err != nil {
		return provider.Credentials{}, err
	}
	// The client that issued the grant, never simply the default one: a
	// refresh token only works with the registration it came from, and the
	// console's web client and the CLI's installed client are two.
	//
	// Read under the lock the source is registered under, so that a secret
	// that opens meanwhile (OpenWebClient) reaches this source one way or the
	// other. An unusable client is no reason to refuse the mailbox: the
	// source uses the access token it has.
	r.mu.Lock()
	config, unusable, err := r.grantConfig(a)
	source, ok := r.sources[a.ID]
	if err == nil && !ok {
		// Built on the daemon's context, not the caller's: oauth2 reuses that
		// context for every future refresh, so a request-scoped one would
		// make refreshes fail the moment that request ended.
		//nolint:contextcheck // the daemon's lifetime is the correct scope
		source = newTokenSource(r.baseCtx, a.ID, config, token, r.repo)
		if a.OAuthClient == ClientWeb {
			source.kind, source.unusable, source.heard = a.Provider, unusable, r.hearWebClient
		}
		r.sources[a.ID] = source
	}
	r.mu.Unlock()
	if err != nil {
		if errors.Is(err, ErrNotConfigured) {
			// Its client was taken out of the environment. The account can
			// do nothing until it is put back or the account re-authorised,
			// and it says so rather than failing each use in its own words.
			//nolint:errcheck // the error below is what the caller acts on
			_, _ = r.repo.Transition(context.WithoutCancel(ctx), a.ID, []State{StateActive}, StateError, ReasonClientMissing)
		}
		return provider.Credentials{}, err
	}
	if a.State == StateError && a.StateReason == ReasonClientMissing {
		// And put back: nothing else would ever clear this reason.
		//nolint:errcheck // a stale reason is cosmetic; the credentials are good
		_, _ = r.repo.Transition(ctx, a.ID, []State{StateError}, StateActive, "")
	}

	return provider.Credentials{User: a.LoginUser, Tokens: source}, nil
}

// RemoveOwner deletes for good the mailboxes that go with a person — those
// of their personal workspace, and those of every local team whose only
// member they are (workspace.GoesWithPersonSQL), removed ones included, with
// everything a deletion for good takes and their entries in the mailbox
// journal —
// and drops every consent attempt they started anywhere, in one transaction
// that also then completes: the caller deletes the person there, so either
// all of it happens or none does. A team mailbox of a team others are in, or
// of a team from another source, stays: it is the team's. before runs
// first in that transaction; nil checks nothing. Once it has committed, the
// registry lets go of those accounts as Remove does: their token sources and
// cached mailboxes, and any listener or device poll still waiting on their
// behalf. It reports how many accounts it deleted.
func (r *Registry) RemoveOwner(ctx context.Context, userID string, before, also func(*sql.Tx) error) (int, error) {
	removed, attempts, grants, err := r.repo.deleteOwner(ctx, userID, before, also, r.revokes())
	if err != nil {
		return 0, err
	}
	r.stopDropped(attempts)
	for _, id := range removed {
		r.stopWaiting(id)
		r.forget(id)
	}
	r.revokeGrants(ctx, grants)
	return len(removed), nil
}

// Scrub empties the database's write-ahead log, so that what a removal just
// deleted is gone from the files on disk and not only from the tables. Callers
// run it once the deletion has committed; see store.Scrub.
func (r *Registry) Scrub(ctx context.Context) error { return r.repo.store.Scrub(ctx) }

// StopFlowsBy ends every consent attempt a person started: its row, so its
// redirect is refused, what the mailbox that waited for it says
// (store.EndAttemptsTx), and the listener or poll the daemon runs for it.
// Used when the person is disabled or suspended, who must not finish
// connecting a mailbox afterwards.
func (r *Registry) StopFlowsBy(ctx context.Context, userID string) error {
	attempts, err := r.repo.deleteFlowsBy(ctx, userID)
	if err != nil {
		return err
	}
	r.stopDropped(attempts)
	return nil
}

// forget lets go of what is cached for an account: its mailbox, and its
// token source, retired. A mailbox being built meanwhile is built again
// (Mailbox).
func (r *Registry) forget(accountID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.forgets++
	if mb, ok := r.mailboxes[accountID]; ok {
		//nolint:errcheck // dropping a cached factory, nothing to report
		_ = mb.Close()
		delete(r.mailboxes, accountID)
	}
	// Every caller is done with this grant: replaced, refused or removed.
	// A connection still opening with it must not write back over the next.
	if source, ok := r.sources[accountID]; ok {
		source.retire()
	}
	delete(r.sources, accountID)
}

// Close releases every cached mailbox and stops every consent attempt,
// waiting for their listeners to close.
func (r *Registry) Close() error {
	r.mu.Lock()
	for id, mb := range r.mailboxes {
		//nolint:errcheck // shutting down
		_ = mb.Close()
		delete(r.mailboxes, id)
	}
	waiting := make([]*waiter, 0, len(r.waiting))
	for id, w := range r.waiting {
		waiting = append(waiting, w)
		delete(r.waiting, id)
	}
	r.mu.Unlock()

	for _, w := range waiting {
		w.cancel()
	}
	for _, w := range waiting {
		select {
		case <-w.done:
		case <-time.After(stopWait):
		}
	}
	return nil
}

// closeLoopback unwinds a listener whose flow could not be started.
//
// Close makes its own bounded shutdown context on purpose: the caller's may
// already be cancelled, and the listener still has to stop.
//
//nolint:contextcheck // see above
func (r *Registry) closeLoopback(l *loopbackServer) {
	if l != nil {
		//nolint:errcheck // unwinding a failed start
		_ = l.Close()
	}
}

// clientConfig builds the OAuth configuration a consent runs under, for one
// of an account's provider's clients: ClientInstalled or ClientWeb.
func (r *Registry) clientConfig(a Account, client, redirect string) (*oauth2.Config, error) {
	registration, err := r.registration(a.Provider, client, a.Tenant)
	if err != nil {
		return nil, err
	}
	if client != ClientWeb {
		client = ClientInstalled
	}
	return configFor(a.Provider, registration, client, redirect, false)
}

// grantConfig is the OAuth configuration an account's grant refreshes under,
// that of the client that issued it, and whether that client is unusable:
// the configuration then has no secret, and nothing may be asked with it.
// For a caller holding mu.
func (r *Registry) grantConfig(a Account) (config *oauth2.Config, unusable bool, err error) {
	registration, err := r.registered(a.Provider, a.OAuthClient, a.Tenant)
	if err != nil {
		return nil, false, err
	}
	which := ClientInstalled
	if a.OAuthClient == ClientWeb {
		which = ClientWeb
	}
	config, err = configFor(a.Provider, registration, which, "", false)
	return config, registration.Unusable, err
}

// registration is a provider's registration for one of its clients,
// ClientInstalled or ClientWeb, with tenant in place of its own for
// Microsoft when tenant is not empty, for a consent to run under. A web
// client whose sealed secret has not opened is ErrClientRejected, with the
// provider asked nothing: no consent starts under one (Availability), so
// this is the return of one that started before a restart.
func (r *Registry) registration(kind provider.Kind, client, tenant string) (OAuthClient, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	registration, err := r.registered(kind, client, tenant)
	if err != nil {
		return OAuthClient{}, err
	}
	if registration.Unusable {
		return OAuthClient{}, fmt.Errorf("%w: %s", ErrClientRejected, notOpened)
	}
	return registration, nil
}

// registered is registration for a caller holding mu, a client that is
// unusable included.
func (r *Registry) registered(kind provider.Kind, client, tenant string) (OAuthClient, error) {
	var registration OAuthClient
	switch kind {
	case provider.KindGmail:
		registration = r.google
		if client == ClientWeb {
			registration = r.googleWeb
		}
	case provider.KindMicrosoft:
		registration = r.microsoft
		if client == ClientWeb {
			registration = r.microsoftWeb
		}
		if tenant != "" {
			registration.Tenant = tenant
		}
	default:
		return OAuthClient{}, fmt.Errorf("%w: %s accounts do not use OAuth", ErrNotOAuth, kind)
	}
	return registration, nil
}

// microsoftTenant is the tenant a new Microsoft mailbox is authorized
// under, and kept: the deployment's, or common, which covers work and
// personal accounts.
func (r *Registry) microsoftTenant() string { return orDefault(r.microsoft.Tenant, "common") }

// applyServerDefaults fills in the hosts a provider uses, so a person adding a
// Gmail account does not have to know them.
func applyServerDefaults(a *Account, req AddRequest) {
	switch {
	case req.ICloud:
		// Apple's servers, and only those: they are what makes the account
		// iCloud, and Add has already refused a request that named others.
		a.IMAPHost, a.IMAPPort = icloudIMAPHost, icloudIMAPPort
		a.SMTPHost, a.SMTPPort, a.SMTPTLS = icloudSMTPHost, icloudSMTPPort, icloudSMTPTLS
		return
	case a.Provider == provider.KindGmail:
		a.IMAPHost, a.IMAPPort = "imap.gmail.com", 993
		a.SMTPHost, a.SMTPPort, a.SMTPTLS = "smtp.gmail.com", 465, "implicit"
	case a.Provider == provider.KindMicrosoft:
		a.IMAPHost, a.IMAPPort = "outlook.office365.com", 993
		a.SMTPHost, a.SMTPPort, a.SMTPTLS = "smtp.office365.com", 587, "starttls"
	}
	// Explicit values win, so an unusual deployment is still reachable, with
	// a password: a grant goes to its provider's own servers (checkServers).
	if req.IMAPHost != "" {
		a.IMAPHost = req.IMAPHost
	}
	if req.IMAPPort != 0 {
		a.IMAPPort = req.IMAPPort
	}
	if req.SMTPHost != "" {
		a.SMTPHost = req.SMTPHost
	}
	if req.SMTPPort != 0 {
		a.SMTPPort = req.SMTPPort
	}
	if req.SMTPTLS != "" {
		a.SMTPTLS = req.SMTPTLS
	}
	if a.SMTPTLS == "" {
		a.SMTPTLS = "starttls"
	}
	if a.IMAPPort == 0 {
		a.IMAPPort = 993
	}
	if a.SMTPPort == 0 {
		a.SMTPPort = 587
	}
}

// GuessProvider picks a provider from the address, so the common cases need no
// flag.
func GuessProvider(email string) provider.Kind {
	_, domain, _ := strings.Cut(strings.ToLower(email), "@")
	switch domain {
	case "gmail.com", "googlemail.com":
		return provider.KindGmail
	case "outlook.com", "hotmail.com", "live.com", "msn.com":
		return provider.KindMicrosoft
	default:
		return provider.KindIMAP
	}
}

func newAccountID() string {
	raw := make([]byte, 8)
	if _, err := rand.Read(raw); err != nil {
		// crypto/rand does not fail in practice, and an account id that is
		// not unique would attach one mailbox's mail to another.
		panic("account: cannot read random bytes: " + err.Error())
	}
	return "acc_" + hex.EncodeToString(raw)
}

func randomState() (string, error) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("account: read random: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(raw), nil
}
