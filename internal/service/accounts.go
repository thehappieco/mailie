package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"net/mail"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/thehappieco/mailie/internal/account"
	"github.com/thehappieco/mailie/internal/auth"
	"github.com/thehappieco/mailie/internal/netguard"
	"github.com/thehappieco/mailie/internal/provider"
	"github.com/thehappieco/mailie/internal/store"
	"github.com/thehappieco/mailie/internal/workspace"
)

// liveListTimeout bounds a folder listing that talks to the mail server.
const liveListTimeout = 45 * time.Second

// Account is how an account is presented to a caller.
type Account struct {
	ID string `json:"id"`
	// WorkspaceID is the workspace the mailbox belongs to, which never
	// changes: a person's personal workspace, a team, or the operator's.
	WorkspaceID string `json:"workspace_id"`
	Email       string `json:"email"`
	DisplayName string `json:"display_name,omitempty"`
	Provider    string `json:"provider"`
	AuthKind    string `json:"auth_kind"`
	State       string `json:"state"`
	StateReason string `json:"state_reason,omitempty"`
	// SyncTier is what the server's capabilities chose, once known. Visible
	// because it explains how quickly flag changes are noticed.
	SyncTier     string `json:"sync_tier,omitempty"`
	SaveSentCopy bool   `json:"save_sent_copy"`
	LastOKAt     int64  `json:"last_ok_at,omitempty"`
	LastError    string `json:"last_error,omitempty"`
	// PasswordRefused is a password mailbox whose mail server refused its
	// password twice in a row or more (store.PasswordRefused): its state
	// stays active, and nothing works on it until a login does or whoever
	// manages it gives the new password (ReplacePassword).
	PasswordRefused bool `json:"password_refused,omitempty"`
	// Login is what a password mailbox signs in as, and where: only for a
	// caller who manages it, who is asked for its password.
	Login     *AccountLogin `json:"login,omitempty"`
	CreatedAt int64         `json:"created_at"`
	// Connected says the mailbox connected once: something to sign in to it
	// with was stored. One that never did is deleted for good at once when
	// it is removed, never kept, and an admin who linked it may abandon it.
	// Its state does not say: authorizing a mailbox again puts it back to
	// pending_auth, credentials and all.
	Connected bool `json:"connected"`
	// Sync is where the account's sync stands, as GET
	// /v1/accounts/{id}/sync reports it.
	Sync AccountSync `json:"sync"`
	// Actions says whether the account has somewhere to archive to and a
	// trash folder, as its folder index shows: a console offers those
	// actions only where they can be done. Whether they may be done is the
	// owner's consent, which is theirs to read.
	Actions AccountActions `json:"actions"`
	// Send says whether the account can send for this caller, consent
	// aside: a console lists it as a From only when it can.
	Send AccountSend `json:"send"`
	// Access is what this caller may do with the mailbox: their grant, as
	// far as their credential's scope reaches.
	Access AccountAccess `json:"access"`
	// MailboxKey is the mailbox's key pair at its current epoch
	// (docs/key-scheme.md section 8), for a person signed in: what a grant of
	// it opens to, which their console checks. Absent for a mailbox without
	// a key, read by the flag alone, and for every API key, which seals and
	// opens nothing.
	MailboxKey *MailboxKeyPair `json:"mailbox_key,omitempty"`
}

// AccountLogin is a password mailbox's sign-in, without its password.
type AccountLogin struct {
	// User is the name it signs in with, which is not always its address: an
	// iCloud+ custom domain signs in with the account's own iCloud address.
	User string `json:"user"`
	// Server is its IMAP host.
	Server string `json:"server"`
}

// Folder is how a folder is presented.
type Folder struct {
	// ID is the folder's id in the index: what a message search filters
	// by. Only a listing that comes from the index has it; a live listing
	// has nothing indexed to filter.
	ID          int64  `json:"id,omitempty"`
	Name        string `json:"name"`
	DisplayName string `json:"display_name"`
	Role        string `json:"role,omitempty"`
	// RoleSource says how the role was decided, which is the difference
	// between "the server told us" and "we matched a localised name".
	RoleSource string `json:"role_source,omitempty"`
	Selectable bool   `json:"selectable"`
	Synced     bool   `json:"synced"`
	Messages   uint32 `json:"messages,omitempty"`
	Unseen     uint32 `json:"unseen,omitempty"`
	// SyncState is set when the listing comes from the index: "new",
	// "initial", "live", "resync", "error" or "disabled". The counts are then
	// what is indexed, not what the server holds, and exist only for folders
	// that are synced.
	SyncState string `json:"sync_state,omitempty"`
}

// AddAccountRequest registers an account.
type AddAccountRequest struct {
	Email string `json:"email"`
	// DisplayName is the mailbox's name, held to the one name rule
	// (checkMailboxName). The console names a mailbox once it is connected
	// (RenameAccount); a console of the release before, the command line and
	// API callers may still name it here.
	DisplayName string `json:"display_name,omitempty"`
	Provider    string `json:"provider,omitempty"`
	Password    string `json:"password,omitempty"`
	IMAPHost    string `json:"imap_host,omitempty"`
	IMAPPort    int    `json:"imap_port,omitempty"`
	SMTPHost    string `json:"smtp_host,omitempty"`
	SMTPPort    int    `json:"smtp_port,omitempty"`
	SMTPTLS     string `json:"smtp_tls,omitempty"`
	LoginUser   string `json:"login_user,omitempty"`
	Flow        string `json:"flow,omitempty"`
	InitialDays int    `json:"initial_days,omitempty"`
	SaveSent    *bool  `json:"save_sent_copy,omitempty"`
	// WorkspaceID is where the mailbox goes: empty is the person's personal
	// workspace, or the operator workspace for an instance key. A team takes
	// a mailbox from its owners and admins.
	WorkspaceID string `json:"workspace_id,omitempty"`
	// SyncConsentVersion, for a team mailbox, gives the team's consent to
	// sync it with the link, on the team's behalf: it must name the current
	// revision of the sync text. Left out, the mailbox is linked with sync
	// off, until an owner or an admin turns it on (PUT
	// /v1/accounts/{id}/sync), which is how the console gives it now, once
	// the mailbox is connected; a console of the release before and API
	// callers may still send it. A personal mailbox syncs under its person's
	// own consent, and an operator mailbox is switched on by the operator:
	// neither takes it.
	SyncConsentVersion string `json:"sync_consent_version,omitempty"`
	// PublicKey, Namespace and Grant are the mailbox's first key, which the
	// browser of the person linking it made (docs/key-scheme.md sections 8
	// and 12.11): the public half of the key pair, base64url of 32 bytes; a
	// namespace, a lowercase UUIDv4 no other mailbox uses; and the linker's
	// own grant at epoch 1, base64url of 88 bytes. A person's link carries
	// all three, after a fresh step-up; an instance key's carries none, since
	// an operator mailbox has no key.
	PublicKey string `json:"public_key,omitempty"`
	Namespace string `json:"namespace,omitempty"`
	Grant     string `json:"grant,omitempty"`
}

// AuthFlow is what a caller needs to finish consent.
type AuthFlow struct {
	// Flow says what to do with the rest: "web" means send the browser to
	// AuthURL and expect it back at the console's /oauth/return; "loopback"
	// means open AuthURL and wait while the daemon catches the redirect;
	// "pasted" means paste back the address the browser ends on; "device"
	// means show UserCode and VerificationURI.
	Flow string `json:"flow"`
	// AuthURL is where the person must go. Empty for the device flow.
	AuthURL string `json:"auth_url,omitempty"`
	// State ties a pasted redirect back to this flow.
	State string `json:"state,omitempty"`
	// UserCode and VerificationURI are the device flow.
	UserCode        string `json:"user_code,omitempty"`
	VerificationURI string `json:"verification_uri,omitempty"`
	ExpiresAt       int64  `json:"expires_at,omitempty"`
}

// AddAccountResult is an account and, when consent is needed, how to give it.
type AddAccountResult struct {
	Account Account   `json:"account"`
	Auth    *AuthFlow `json:"auth,omitempty"`
}

// ListAccounts returns the accounts this caller may see: every one they hold
// a grant on in a workspace they are an active member of, or, for an instance
// key, the operator workspace's. workspaceID narrows to one workspace; empty
// is every one.
func (s *Service) ListAccounts(ctx context.Context, p Principal, workspaceID string) ([]Account, error) {
	if err := refuseDelegated(p); err != nil {
		return nil, err
	}
	if err := s.authorize(p, auth.ScopeRead); err != nil {
		return nil, err
	}
	if err := s.inWorkspace(ctx, p, workspaceID); err != nil {
		return nil, err
	}
	v := s.visibility(p)
	v.Workspace = workspaceID
	all, err := s.accounts.Repo().ListVisible(ctx, v)
	if err != nil {
		return nil, E(CodeInternal, "listing accounts failed", err)
	}
	mayAccess := make([]account.Account, 0, len(all))
	for _, a := range all {
		if p.MayAccess(a.ID) {
			mayAccess = append(mayAccess, a)
		}
	}
	return s.present(ctx, p, mayAccess...), nil
}

// GetAccount returns one account: its card, which any grant shows.
func (s *Service) GetAccount(ctx context.Context, p Principal, id string) (Account, error) {
	if err := refuseDelegated(p); err != nil {
		return Account{}, err
	}
	a, err := s.authorizeAccount(ctx, p, auth.ScopeRead, id, needCard)
	if err != nil {
		return Account{}, err
	}
	return s.present(ctx, p, a)[0], nil
}

// present renders accounts with their sync.
//
// A sync status that cannot be read shows the account as not syncing, with
// a warning in the log, rather than failing: a listing is how a person finds
// the account to fix, and an account just added or authorised must be
// returned whatever the engine says.
func (s *Service) present(ctx context.Context, p Principal, accounts ...account.Account) []Account {
	return s.presentWith(ctx, p, workspace.Flags{}, accounts...)
}

// presentDone renders the mailbox a write of the caller's has just changed,
// under a time of its own (afterCommit), whatever reading it back took of
// another. held is the access that write asked them for, or gave them: what
// is shown of it when it cannot be read.
func (s *Service) presentDone(ctx context.Context, p Principal, held workspace.Flags, a account.Account) Account {
	readCtx, cancel := s.afterCommit(ctx)
	defer cancel()
	return s.presentWith(readCtx, p, held, a)[0]
}

// presentWith is present, showing unread as the caller's access to each
// account when that cannot be read.
func (s *Service) presentWith(ctx context.Context, p Principal, unread workspace.Flags, accounts ...account.Account) []Account {
	out := make([]Account, 0, len(accounts))
	if len(accounts) == 0 {
		return out
	}
	permitted, err := s.syncPermitted(ctx, accounts)
	if err != nil {
		s.log.Warn("reading whether sync is on failed; showing it off", "err", err)
		permitted = map[string]bool{}
	}
	ids := make([]string, 0, len(accounts))
	for _, a := range accounts {
		ids = append(ids, a.ID)
	}
	grants, err := s.grantsOf(ctx, p, ids...)
	if err != nil {
		// Shown as no access, but for what a write proved a moment ago:
		// every use asks again, and would refuse the same way.
		s.log.Warn("reading the caller's access failed; showing none but what their change needed", "err", err)
		grants = make(map[string]workspace.Flags, len(ids))
		for _, id := range ids {
			grants[id] = unread
		}
	}
	// The mailbox keys and who waits for one, for a person signed in only:
	// a key seals and opens nothing (docs/key-scheme.md section 12.15).
	keyPairs, waiting := s.keysOf(ctx, p, ids)
	// The sender's own name: a message goes out under the name of whoever
	// sends it, whoever linked the mailbox.
	fromName := s.fromName(ctx, p)
	for _, a := range accounts {
		shown := presentAccount(a)
		st, err := s.syncOf(ctx, a, permitted[a.ID])
		if err != nil {
			s.log.Warn("reading an account's sync status failed; showing it off", "account", a.ID, "err", err)
			st = withHold(AccountSync{Enabled: permitted[a.ID], State: syncOff}, a)
		}
		held := intersect(grants[a.ID], scopeFlags(p.Scope))
		shown.Sync = st
		shown.Actions = s.actionsOf(ctx, a)
		shown.Access = presentAccess(held)
		shown.Access.WaitingKey = waiting[a.ID]
		if held.Manage && !a.UsesOAuth() {
			shown.Login = &AccountLogin{User: a.LoginUser, Server: a.IMAPHost}
		}
		if k, ok := keyPairs[a.ID]; ok {
			pair := presentKeyPair(k)
			shown.MailboxKey = &pair
		}
		shown.Send = sendOf(a, held)
		if shown.Send.Available {
			shown.Send.FromName = fromName
		}
		out = append(out, shown)
	}
	return out
}

// keysOf reads, for a person signed in, the key pair at its current epoch of
// each mailbox named that has one, and those on which they wait for the key:
// they hold read, and no grant at its current epoch. Nothing for a key. One
// that cannot be read shows no key, with a warning in the log: every use of
// the mailbox asks again.
func (s *Service) keysOf(ctx context.Context, p Principal, ids []string) (map[string]workspace.KeyPair, map[string]bool) {
	if !p.IsSession() || s.workspaces == nil {
		return nil, nil
	}
	pairs, err := s.workspaces.CurrentKeys(ctx, ids)
	if err != nil {
		s.log.Warn("reading the mailbox keys failed; showing none", "err", err)
		pairs = nil
	}
	waiting, err := s.workspaces.WaitingForKey(ctx, p.UserID, ids)
	if err != nil {
		s.log.Warn("reading who waits for a mailbox key failed; showing nobody", "err", err)
		waiting = nil
	}
	return pairs, waiting
}

// AddAccount links a mailbox and starts consent where needed.
//
// It goes into the workspace the request names, or the person's personal
// workspace, or the operator workspace for an instance key (linkInto says who
// may link where). The person who links it gets read, act and send on it and
// manages it by their role; the consent flow is theirs. A personal mailbox
// syncs under its person's own consent; a team mailbox under its workspace's,
// which the link gives when it names the current sync text, and otherwise an
// owner or an admin gives later.
//
// A person links a mailbox with its key (docs/key-scheme.md sections 8 and
// 12.11): the key pair's public half, its namespace and their own grant,
// which their browser made, written in the transaction that creates the
// mailbox, on the password and the OAuth paths alike. That needs an account
// key of theirs (conflict without one) and a fresh step-up, asked before the
// mail server is dialled and again in that transaction. An instance key links
// an operator mailbox, which has no key.
//
// A person's password mailbox is refused, rate_limited, without its mail
// server asked anything, past a few logins that servers refused lately: the
// person's, or anybody's as that login at that server (loginTries). An add is
// a guess at a password, made from this server's address.
//
// The link gate (linkgate.go) is asked last of the rest, before anything is
// dialled or stored, and told once a password mailbox was stored; one added
// for OAuth is linked at its first authorization, which tells it then.
func (s *Service) AddAccount(ctx context.Context, p Principal, req AddAccountRequest) (AddAccountResult, error) {
	if err := refuseDelegated(p); err != nil {
		return AddAccountResult{}, err
	}
	created, flow, err := s.addAccount(ctx, p, req, nil)
	if err != nil {
		return AddAccountResult{}, err
	}
	result := AddAccountResult{Account: s.present(ctx, p, created)[0]}
	if flow != nil {
		result.Auth = presentFlow(flow)
	}
	return result, nil
}

// addAccount is AddAccount's act, for a person signed in elsewhere too
// (SignedInActs.Add): the mailbox it created, and the consent it started. proof
// is that person's, and nil for a session and a key; a person acting through an
// extension without one is refused (linkKeyFor).
//
// With a proof, whose workspace is the one linked into, the mailbox has no key
// and nil means that it is stored, with its password: an error, that nothing
// is. What a session is asked is asked as it always was, in the same order.
func (s *Service) addAccount(ctx context.Context, p Principal, req AddAccountRequest, proof *signedInProof,
) (account.Account, *account.AuthFlow, error) {
	if err := s.authorize(p, auth.ScopeAdmin); err != nil {
		return account.Account{}, nil, err
	}
	if len(p.AccountIDs) > 0 {
		// It could never see what it made: its restriction names accounts
		// that existed when it was issued.
		return account.Account{}, nil, E(CodeNotAuthorized,
			"a key restricted to some accounts cannot add new ones", nil)
	}
	add, err := s.checkAddRequest(p, req)
	if err != nil {
		return account.Account{}, nil, proof.ofValue(err)
	}
	if add.Key, add.Keyless, err = linkKeyFor(p, proof, req); err != nil {
		return account.Account{}, nil, err
	}
	into := strings.TrimSpace(req.WorkspaceID)
	if proof != nil {
		// Before anything that speaks of the workspace: whether they are who
		// they say they are now.
		if err := s.requireStanding(ctx, p, proof, linkStanding); err != nil {
			return account.Account{}, nil, err
		}
		into, add.Beside = proof.WorkspaceID, proof.Beside
	}
	link, err := s.linkInto(ctx, p, into, req.SyncConsentVersion)
	if err != nil {
		return account.Account{}, nil, proof.ofValue(err)
	}
	add.WorkspaceID, add.SyncConsent = link.workspaceID, link.consent
	add.Check = s.linkCheck(p, proof, link.check)
	if link.team {
		// The transaction that creates the mailbox runs link.check again.
		if err := s.fresh(ctx, p, FreshAct{Kind: FreshLink, WorkspaceID: link.workspaceID}); err != nil {
			return account.Account{}, nil, err
		}
		if proof != nil {
			// What the answer applied may have ended their place in the team,
			// and no mail server is asked anything for whoever lost it.
			if err := s.precheck(ctx, func(tx *sql.Tx) error { return add.Check(ctx, tx) }); err != nil {
				return account.Account{}, nil, fromWorkspace(err, "reading the workspace failed")
			}
		}
	}
	if p.IsPerson() {
		// The person's account key, and that they proved who they are (a
		// session's step-up) before the login a password account costs; the
		// transaction that creates the mailbox asks for the proof again, which
		// is the one that counts.
		if err := s.requireAccountKey(ctx, p); err != nil {
			return account.Account{}, nil, err
		}
		if err := s.requireStanding(ctx, p, proof, linkStanding); err != nil {
			return account.Account{}, nil, err
		}
	}
	// The last question before anything is dialled or stored, by its
	// address on the password and the OAuth paths alike.
	if err := s.beforeLink(ctx, p, link.workspaceID, link.team, LinkByAddress); err != nil {
		return account.Account{}, nil, proof.ofGate(err)
	}
	if add.Password != "" {
		// Before anything is begun, and before a try is spent on it.
		if err := account.TimeToProve(ctx); err != nil {
			return account.Account{}, nil, fromAccount(err, "adding the account failed")
		}
	}
	settle := func(error) {}
	if add.Password != "" && p.IsPerson() {
		var wait time.Duration
		var ok bool
		if settle, wait, ok = s.logins.take(addTry(p, add)); !ok {
			return account.Account{}, nil, Retryable("too many logins were refused by mail servers lately, or never "+
				"answered; nothing was added, wait before trying again", wait, nil)
		}
	}

	proof.begin()
	created, flow, err := s.accounts.Add(ctx, add)
	settle(err)
	if created.ID != "" {
		s.afterLink(ctx, p, created)
	}
	if err != nil {
		// The account row may exist in pending_auth even when consent could
		// not be started; that is recoverable through oauth/start.
		return account.Account{}, nil, fromAccount(err, "adding the account failed")
	}
	return created, flow, nil
}

// linkCheck is what the transaction that creates a mailbox asks: into, the
// caller's place in its workspace, and that they still proved who they are.
// A session's step-up is asked last, as it always was. A person signed in
// elsewhere is asked for their proof first: a membership held meanwhile
// (workspace.HeldTx) would be read as one that ended.
func (s *Service) linkCheck(p Principal, proof *signedInProof, into func(context.Context, *sql.Tx) error,
) func(context.Context, *sql.Tx) error {
	if !p.IsPerson() {
		return into
	}
	// Under the context the write gives it, never the request's.
	return func(ctx context.Context, tx *sql.Tx) error {
		if proof != nil {
			if err := s.standingTx(ctx, tx, p, proof, linkStanding); err != nil {
				return err
			}
			return into(ctx, tx)
		}
		if into != nil {
			if err := into(ctx, tx); err != nil {
				return err
			}
		}
		return s.standingTx(ctx, tx, p, nil, linkStanding)
	}
}

// afterLink is what an add does once its mailbox is stored: the mailbox is
// there, and its linker reads it, whether or not its consent could be started.
// It has a recover of its own, since nothing here can undo the commit, and
// what fails here must not be answered as an add that did not happen: the
// link gate runs an extension's code.
func (s *Service) afterLink(ctx context.Context, p Principal, created account.Account) {
	defer func() {
		if v := recover(); v != nil {
			// Never what it says: an extension's panic may quote anything.
			s.log.Error("a mailbox was linked, but what follows a link failed", "account", created.ID,
				"workspace", created.WorkspaceID, "panic", fmt.Sprintf("%T", v))
		}
	}()
	s.accessChanged()
	if created.SyncConsent.At != 0 {
		s.log.Info("team mailbox linked with its workspace's consent to sync", "account", created.ID,
			"workspace", created.WorkspaceID, "by", p.Actor(), "version", created.SyncConsent.Version)
	}
	if !created.UsesOAuth() {
		// A password mailbox is stored with its password, after one login
		// worked: linked. One added for OAuth is linked at its first
		// authorization, which the registry tells on whichever path stored
		// its grant (firstGranted).
		s.linked(ctx, p, created, LinkByAddress)
	}
}

// addTry is the login an add by a person is about to try. Apple's server is
// one, whether it was named or is iCloud's.
func addTry(p Principal, add account.AddRequest) loginTry {
	try := loginTry{userID: p.UserID, server: add.IMAPHost, loginUser: add.LoginUser}
	if add.ICloud || (account.Account{Provider: add.Provider, IMAPHost: add.IMAPHost}).IsICloud() {
		try.server = account.ICloud
	}
	if try.server == "" {
		try.server = string(add.Provider)
	}
	if strings.TrimSpace(try.loginUser) == "" {
		try.loginUser = add.Email
	}
	return try
}

// checkAddRequest validates what can be checked before anything is stored,
// and decides the provider and the consent flow. The mailbox's key is
// linkKeyFor's.
//
// Here rather than in the registry so every message is one this layer wrote
// and knows is safe to show: a registry error can carry a database constraint
// or a server's banner, and those stay in the log.
func (s *Service) checkAddRequest(p Principal, req AddAccountRequest) (account.AddRequest, error) {
	email := strings.TrimSpace(req.Email)
	if email == "" {
		return account.AddRequest{}, E(CodeBadRequest, "an email address is required", nil)
	}
	if parsed, err := mail.ParseAddress(email); err != nil || parsed.Name != "" || parsed.Address != email {
		// Without the parser's error, which repeats what was typed: a password
		// typed in the wrong field would reach the log with it.
		return account.AddRequest{}, E(CodeBadRequest, "that is not a valid email address", nil)
	}
	kind, icloud, err := chooseProvider(email, req.Provider)
	if err != nil {
		return account.AddRequest{}, err
	}
	name, err := checkMailboxName(req.DisplayName)
	if err != nil {
		return account.AddRequest{}, err
	}
	add := account.AddRequest{
		Email: email, DisplayName: name, Provider: kind, Password: req.Password,
		IMAPHost: strings.TrimSpace(req.IMAPHost), IMAPPort: req.IMAPPort,
		SMTPHost: strings.TrimSpace(req.SMTPHost), SMTPPort: req.SMTPPort, SMTPTLS: req.SMTPTLS,
		LoginUser: req.LoginUser, InitialDays: req.InitialDays, SaveSentCopy: req.SaveSent,
		LinkerID: p.UserID, LinkedBy: p.Actor(), ICloud: icloud,
	}
	if icloud {
		// Set at all, it is for an iCloud+ custom domain: Apple refuses that
		// address as a sign-in and wants the account's own iCloud address.
		add.LoginUser = strings.TrimSpace(req.LoginUser)
	}

	switch {
	case req.Password != "" && kind == provider.KindMicrosoft:
		// Not a limitation of this server: Exchange Online disabled basic
		// auth for IMAP in 2022 and it cannot be turned back on.
		return account.AddRequest{}, E(CodeBadRequest,
			"Microsoft no longer accepts a password for IMAP; this account must use OAuth", nil)
	case req.Password != "" && !passwordAllowed(p, kind):
		return account.AddRequest{}, E(CodeBadRequest,
			"Gmail accounts are connected with Google sign-in here, not with a password", nil)
	case icloud && req.Password == "":
		// Apple has no OAuth for this server to use: its XOAUTH2 is for its
		// partner programme.
		return account.AddRequest{}, E(CodeBadRequest,
			"an iCloud account needs an app-specific password, made at account.apple.com", nil)
	case icloud && add.NamesServers():
		return account.AddRequest{}, E(CodeBadRequest,
			"an iCloud account always uses Apple's servers; imap_host, imap_port, smtp_host, smtp_port "+
				"and smtp_tls cannot be set (name provider imap to use other servers)", nil)
	case icloud && add.LoginUser != "" && !bareAddress(add.LoginUser):
		// Apple's SMTP signs in only with a whole address, and one login
		// serves both servers: a name alone would pass IMAP and fail sending.
		return account.AddRequest{}, E(CodeBadRequest,
			"an iCloud login_user must be a whole address, such as name@icloud.com", nil)
	case kind == provider.KindIMAP && p.UserID != "" && googleMailbox(email, add.IMAPHost):
		// Gmail by another name — a Workspace domain, or "other IMAP" with an
		// app password: the same reasons apply, and so does Gmail's profile.
		return account.AddRequest{}, E(CodeBadRequest,
			"Gmail accounts are connected with Google sign-in here, not with a password", nil)
	case req.Password == "" && kind == provider.KindIMAP:
		return account.AddRequest{}, E(CodeBadRequest, "a generic IMAP account needs a password", nil)
	case !icloud && kind == provider.KindIMAP && (add.IMAPHost == "" || add.SMTPHost == ""):
		return account.AddRequest{}, E(CodeBadRequest, "a generic IMAP account needs imap_host and smtp_host", nil)
	}
	if p.UserID != "" && req.InitialDays != 0 && req.InitialDays != account.PersonInitialDays {
		// What a person, or a team, consented to is the last 90 days. Only
		// the operator, for an operator mailbox, may reach further back.
		return account.AddRequest{}, Ef(CodeBadRequest, nil,
			"a person's mailbox is synced back %d days; initial_days cannot be changed", account.PersonInitialDays)
	}
	switch req.SMTPTLS {
	case "", "implicit", "starttls":
	default:
		return account.AddRequest{}, E(CodeBadRequest, "smtp_tls must be implicit or starttls", nil)
	}
	for name, port := range map[string]int{"imap_port": req.IMAPPort, "smtp_port": req.SMTPPort} {
		if port < 0 || port > 65535 {
			return account.AddRequest{}, Ef(CodeBadRequest, nil, "%s must be between 1 and 65535", name)
		}
	}

	if req.Password == "" {
		flow, err := s.chooseFlow(p, kind, req.Flow)
		if err != nil {
			return account.AddRequest{}, err
		}
		add.Flow = flow
	}
	return add, nil
}

// linkKeyFor is the key a link writes with its mailbox, by who links it, or
// that it writes none on purpose. A person signed in sends the key their
// browser made; an instance key's mailbox has none; and one linked by a person
// signed in elsewhere, whose browser there holds no account key, starts
// keyless, which needs their proof: a person acting through an extension
// without one links nothing.
func linkKeyFor(p Principal, proof *signedInProof, req AddAccountRequest) (key *workspace.LinkKey, keyless bool, err error) {
	named := req.PublicKey != "" || req.Namespace != "" || req.Grant != ""
	switch {
	case proof.provesFor(p) && !named:
		return nil, true, nil
	case proof != nil, p.IsDelegated():
		return nil, false, errNeedsOwnSession
	case p.IsSession():
		key, err = linkKeyOf(req.PublicKey, req.Namespace, req.Grant)
		return key, false, err
	case named:
		return nil, false, errOperatorKey
	}
	return nil, false, nil
}

// googleMailbox reports whether an address or an IMAP host is Google's.
func googleMailbox(email, imapHost string) bool {
	return account.GuessProvider(email) == provider.KindGmail || provider.IsGmailServer(provider.Caps{}, imapHost)
}

// bareAddress reports whether s is an address and nothing else: no display
// name, no angle brackets, no surrounding text.
func bareAddress(s string) bool {
	parsed, err := mail.ParseAddress(s)
	return err == nil && parsed.Name == "" && parsed.Address == s
}

// chooseProvider decides what an account is: the provider the request
// named, or the one its address implies. iCloud is not a provider.Kind — it
// is stored as generic IMAP on Apple's servers — so it comes back as imap and
// a flag.
func chooseProvider(email, named string) (kind provider.Kind, icloud bool, err error) {
	switch named {
	case "":
		if account.IsICloudAddress(email) {
			return provider.KindIMAP, true, nil
		}
		return account.GuessProvider(email), false, nil
	case account.ICloud:
		return provider.KindIMAP, true, nil
	}
	kind, err = provider.ParseKind(named)
	if err != nil {
		return "", false, E(CodeBadRequest, "provider must be gmail, microsoft, icloud or imap", err)
	}
	return kind, false, nil
}

// maxMailboxName is the longest name a mailbox keeps, in characters (code
// points).
const maxMailboxName = 200

var (
	errMailboxNameLong    = Ef(CodeBadRequest, nil, "a mailbox's name has at most %d characters", maxMailboxName)
	errMailboxNameControl = E(CodeBadRequest, "a mailbox's name has no control characters", nil)
	errRenameKey          = E(CodeNotAuthorized, "an API key never renames a mailbox; its workspace's owners and admins do", nil)
	errRenameNameless     = E(CodeBadRequest, `display_name is required: the mailbox's new name, or "" to clear it`, nil)
	// errRenamedSince is a rename drawn from a label the mailbox no longer
	// holds: renamed since, nothing written.
	errRenamedSince = E(CodeConflict, "this mailbox was renamed since; nothing was renamed", ErrStateChanged)
)

// checkMailboxName is a mailbox's name as it is stored: trimmed of the white
// space around it, at most maxMailboxName characters, valid UTF-8 with no
// control character (Unicode's Cc, as a person's name, auth.NormalizeName; a
// format character, as emoji sequences use, passes). "" is no name. The one
// rule of a rename, an add and a link alike, and of a person's rename an
// extension carries (PersonActs.Rename).
func checkMailboxName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if utf8.RuneCountInString(name) > maxMailboxName {
		return "", errMailboxNameLong
	}
	if !utf8.ValidString(name) || strings.ContainsFunc(name, unicode.IsControl) {
		return "", errMailboxNameControl
	}
	return name, nil
}

// RenameAccountRequest names a mailbox.
type RenameAccountRequest struct {
	// DisplayName is its new name, "" to clear it: required, and held to the
	// one name rule (checkMailboxName).
	DisplayName *string `json:"display_name"`
}

// RenameAccount names a live mailbox, as whoever manages it: a personal
// mailbox's person; a team's active owners and admins by their role, and its
// members holding a stored manage; an instance key with the admin scope, an
// operator mailbox. Never a workspace key, which manages nothing; never a
// removed mailbox, nor anything of a closed or withheld team. The answer is
// the mailbox as GET /v1/accounts/{id} presents it to the caller.
//
// The freshness hook is never asked (freshness.go): a name widens nobody's
// access. Nothing is journaled: no state changed. A followed workspace's
// change mark rises in the rename's transaction (migration 0025's trigger),
// so its next snapshot carries the label. A mailbox that holds the name
// already is not written.
//
// A person's rename an extension carries runs the same act
// (PersonActs.Rename), under these rules: the name trimmed, at most 200
// characters, no control character, "" clearing it, a removed mailbox not
// found.
func (s *Service) RenameAccount(ctx context.Context, p Principal, id string, req RenameAccountRequest) (Account, error) {
	if err := refuseDelegated(p); err != nil {
		return Account{}, err
	}
	if p.IsWorkspaceKey() {
		return Account{}, errRenameKey
	}
	if req.DisplayName == nil {
		return Account{}, errRenameNameless
	}
	name, err := checkMailboxName(*req.DisplayName)
	if err != nil {
		return Account{}, err
	}
	renamed, _, err := s.renameAccount(ctx, p, id, name, nil, nil)
	if err != nil {
		return Account{}, err
	}
	return s.present(ctx, p, renamed)[0], nil
}

// renameAccount is RenameAccount's act, its name checked (checkMailboxName),
// for a request an extension carries for a person too (req: recorded in the
// rename's write, a name the mailbox holds already recorded as having
// changed nothing). held, when not nil, is asked in the rename's write of
// the label the mailbox is reported under then (labelHeldTx): false refuses
// it, conflict (ErrStateChanged), with nothing written. It reports whether
// the name changed.
func (s *Service) renameAccount(ctx context.Context, p Principal, id, name string, req *store.Request,
	held func(label string) bool,
) (account.Account, bool, error) {
	if p.IsWorkspaceKey() {
		return account.Account{}, false, errRenameKey
	}
	a, err := s.authorizeAccount(ctx, p, auth.ScopeAdmin, id, needManage)
	if err != nil {
		return account.Account{}, false, err
	}
	renamed, changed, err := s.accounts.Repo().RenameFor(ctx, req, a.ID, name, func(tx *sql.Tx) error {
		if err := s.managesTx(ctx, tx, p, a); err != nil || held == nil {
			return err
		}
		return labelHeldTx(ctx, tx, a.ID, held)
	})
	var se *Error
	switch {
	case errors.As(err, &se):
		return account.Account{}, false, err
	case requestRefusal(err) != nil:
		return account.Account{}, false, requestRefusal(err)
	case errors.Is(err, account.ErrNotFound):
		return account.Account{}, false, errNoAccount
	case err != nil:
		return account.Account{}, false, E(CodeInternal, "renaming the mailbox failed", err)
	}
	if changed {
		s.log.Info("mailbox renamed", "account", a.ID, "workspace", a.WorkspaceID, "by", p.Actor())
	}
	return renamed, changed, nil
}

// labelHeldTx asks held, inside a rename's transaction, of the label the
// mailbox is reported under now (store.MailboxLabel of its name and
// address, as a snapshot reports it): false is a rename drawn from a label
// the mailbox no longer holds, renamed since (errRenamedSince). A mailbox
// removed meanwhile is not found.
func labelHeldTx(ctx context.Context, tx *sql.Tx, id string, held func(label string) bool) error {
	var name, email string
	err := tx.QueryRowContext(ctx, `SELECT display_name, email FROM accounts WHERE id = ? AND removed_at = 0`, id).
		Scan(&name, &email)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return errNoAccount
	case err != nil:
		return fmt.Errorf("service: reading the mailbox's label: %w", err)
	case !held(store.MailboxLabel(name, email)):
		return errRenamedSince
	}
	return nil
}

// maxMailboxPassword is the longest password a mailbox is given, in bytes:
// the command line's bound too.
const maxMailboxPassword = 4096

// ReplacePasswordRequest gives a mailbox its new password. It is never
// logged, and no error quotes it.
type ReplacePasswordRequest struct {
	Password string `json:"password"`
}

// ReplacePassword gives a password mailbox — iCloud, or any other server that
// takes one — a new password in the place of the one it has, for whoever may
// authorize one of a provider again (StartOAuth): whoever manages it, with no
// step-up, no key and no link gate, a team's asked about first
// (FreshReauthorize) and the caller authorized again after. A mailbox that
// signs in with its provider refuses it.
//
// The password logs in once before it replaces the old one
// (account.Registry.ReplacePassword). One the mail server refuses is
// bad_request, and so, in words of its own, is one it answered by saying that
// IMAP is turned off for the mailbox (account.ErrIMAPOff in its cause), which
// says nothing of the password; one that could not be checked is internal,
// "upstream: …", with a Retry. None changes anything. Past refusedPasswords
// refused ones, or refusedLogins of the person's anywhere, the mailbox takes
// no other for a while, rate_limited, and its server is asked nothing
// (loginTries): a login the server never answered counts among them, and IMAP
// turned off never does. The write asks again who may, and ends what the old
// password's refusals left; the mailbox's consent, pause, hold, index, key and
// grants stay as they are. The answer is the mailbox as GET /v1/accounts/{id}
// presents it to the caller.
func (s *Service) ReplacePassword(ctx context.Context, p Principal, id string, req ReplacePasswordRequest) (Account, error) {
	if err := refuseDelegated(p); err != nil {
		return Account{}, err
	}
	a, err := s.replacePassword(ctx, p, id, req, nil)
	if err != nil {
		return Account{}, err
	}
	readCtx, cancel := s.afterCommit(ctx)
	defer cancel()
	replaced, err := s.accounts.Repo().Get(readCtx, a.ID)
	switch {
	case errors.Is(err, account.ErrNotFound):
		// Removed meanwhile.
		return Account{}, errNoAccount
	case err != nil:
		s.log.Warn("a mailbox's password was replaced, but reading it back failed", "account", a.ID, "err", err)
		// As the write left it: active, and nothing of the old password's
		// refusals (store.EndRefusalTx).
		replaced = a
		replaced.State, replaced.StateReason = account.StateActive, ""
		replaced.LastError, replaced.ConsecutiveFailures, replaced.NextRetryAt = "", 0, time.Time{}
	}
	return s.presentDone(ctx, p, workspace.Flags{Manage: true}, replaced), nil
}

// replacePassword is ReplacePassword's act, for a person signed in elsewhere
// too (SignedInActs.ReplacePassword), up to its commit: the mailbox as it was
// read before it, once its new password is stored, and an error when it is
// not. Nothing after the commit can fail here, a mailbox that goes right after
// included. proof is that person's, and nil for a session and a key, which are
// asked nothing more than who may; a person acting through an extension
// without one is refused.
func (s *Service) replacePassword(ctx context.Context, p Principal, id string, req ReplacePasswordRequest,
	proof *signedInProof,
) (account.Account, error) {
	if err := s.requireStanding(ctx, p, proof, passwordStanding); err != nil {
		return account.Account{}, err
	}
	a, err := s.passwordMailbox(ctx, p, id, proof)
	if err != nil {
		return account.Account{}, err
	}
	if a.UsesOAuth() {
		return account.Account{}, errNotPasswordAccount
	}
	if err := checkNewPassword(req.Password); err != nil {
		return account.Account{}, proof.ofValue(err)
	}
	if teamMailbox(a) && s.asksFresh(p) {
		if err := s.fresh(ctx, p, FreshAct{Kind: FreshReauthorize, WorkspaceID: a.WorkspaceID, AccountID: a.ID}); err != nil {
			return account.Account{}, err
		}
		// As StartOAuth: what the answer applied may have taken the mailbox
		// from them, and nobody dials for someone who no longer manages it, or
		// whose sign-in elsewhere no longer stands.
		if err := s.requireStanding(ctx, p, proof, passwordStanding); err != nil {
			return account.Account{}, err
		}
		if _, err := s.passwordMailbox(ctx, p, id, proof); err != nil {
			return account.Account{}, err
		}
	}
	// Before anything is begun, and before a try is spent on it.
	if err := account.TimeToProve(ctx); err != nil {
		return account.Account{}, fromNewPassword(err)
	}
	try := loginTry{accountID: a.ID}
	if p.IsPerson() {
		try.userID = p.UserID
	}
	settle, wait, ok := s.logins.take(try)
	if !ok {
		// The mailbox's own, or the person's anywhere: this mailbox's server
		// may have refused nothing.
		return account.Account{}, Retryable("too many logins were refused by mail servers lately, or never answered; "+
			"nothing was changed, wait before giving another password", wait, nil)
	}
	proof.begin()
	err = s.accounts.ReplacePassword(ctx, a.ID, req.Password, func(ctx context.Context, tx *sql.Tx) error {
		if err := s.standingTx(ctx, tx, p, proof, passwordStanding); err != nil {
			return err
		}
		if proof != nil {
			// As before the login: to whoever left meanwhile the mailbox does
			// not exist, rather than is one they do not manage.
			if _, err := activeMemberTx(ctx, tx, a.WorkspaceID, p.UserID); err != nil {
				return err
			}
		}
		return s.managesTx(ctx, tx, p, a)
	})
	settle(err)
	if err != nil {
		return account.Account{}, fromNewPassword(err)
	}
	s.log.Info("mailbox password replaced", "account", a.ID, "workspace", a.WorkspaceID, "by", p.Actor())
	return a, nil
}

// passwordMailbox reads the mailbox a new password is for, as whoever manages
// it. With a proof, only of the proof's workspace: one of another, theirs too,
// is not found. A closed team's mailboxes are not found to anybody, so one
// that is not found asks the workspace, which says to its members that it is
// closed.
func (s *Service) passwordMailbox(ctx context.Context, p Principal, id string, proof *signedInProof) (account.Account, error) {
	if proof == nil {
		return s.authorizeAccount(ctx, p, auth.ScopeAdmin, id, needManage)
	}
	a, err := s.accounts.Repo().Get(ctx, id)
	switch {
	case errors.Is(err, account.ErrNotFound), err == nil && a.WorkspaceID != proof.WorkspaceID:
		err = errNoAccount
	case err != nil:
		err = E(CodeInternal, "reading the account failed", err)
	default:
		a, err = s.authorizeAccount(ctx, p, auth.ScopeAdmin, id, needManage)
	}
	if CodeOf(err) == CodeNotFound {
		if open := s.workspaceOpen(ctx, p, proof.WorkspaceID); open != nil {
			err = open
		}
	}
	if err != nil {
		return account.Account{}, err
	}
	return a, nil
}

// readBackTimeout bounds each step of reading a mailbox back after a write
// that is done: the mailbox, then what is shown of it.
const readBackTimeout = 5 * time.Second

// afterCommit is the context a mailbox is read back under once what was asked
// is written: its own time, and none of the request's. What was done is done
// whether or not the caller still waits, and an error would say it was not,
// which sends a person to do it again.
func (s *Service) afterCommit(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), s.readBack)
}

// What a new password is refused for before anything is dialled.
var (
	errNotPasswordAccount = E(CodeBadRequest, "this account signs in with its provider, not a password", account.ErrNotPassword)
	errNoNewPassword      = E(CodeBadRequest, "give the mailbox's new password", nil)
	errNewPasswordTooLong = Ef(CodeBadRequest, nil, "that password is longer than %d bytes", maxMailboxPassword)
)

// checkNewPassword refuses a password no mail server is asked about: none, and
// one past what a mailbox is given.
func checkNewPassword(password string) error {
	switch {
	case password == "":
		return errNoNewPassword
	case len(password) > maxMailboxPassword:
		return errNewPasswordTooLong
	}
	return nil
}

// fromNewPassword renders a new password that was not stored. What the mail
// server said is the log's, never the caller's, and nothing says the
// password.
func fromNewPassword(err error) error {
	var se *Error
	switch {
	case errors.As(err, &se):
		// The write's own check of who may.
		return err
	case errors.Is(err, account.ErrNotFound):
		return errNoAccount
	case errors.Is(err, account.ErrNotPassword):
		return errNotPasswordAccount
	case errors.Is(err, account.ErrLoginRefused):
		return E(CodeBadRequest, "the mail server refused that password; nothing was changed", err)
	case errors.Is(err, account.ErrIMAPOff):
		return E(CodeBadRequest, "the mail server says IMAP is turned off for this mailbox; turn it on in the "+
			"mailbox's own settings, then give the password again; nothing was changed", err)
	case errors.Is(err, account.ErrPrivateHost):
		return fromMailbox(err)
	case errors.Is(err, account.ErrUnreachable):
		// Nobody typed the server, as when a mailbox is added: this is a
		// grant that could not be proved, and is tried again the same way.
		return &Error{Code: CodeInternal, Message: "upstream: the mail server could not be reached to check that " +
			"password, so nothing was changed; try again shortly", Retry: grantRetry, Err: err}
	case errors.Is(err, account.ErrNoTime):
		return &Error{Code: CodeInternal, Message: "too little time was left to check that password with its mail " +
			"server, so nothing was changed; try again shortly", Retry: noTimeRetry, Err: err}
	default:
		return E(CodeInternal, "replacing the mailbox's password failed", err)
	}
}

// managesTx re-reads, inside a write's transaction, that the caller manages
// a mailbox: its workspace open (a withheld team not_authorized, a closed one
// a conflict), then the caller's manage, from their role or a stored flag, or
// the operator's on an operator mailbox. A mailbox removed meanwhile is not
// found.
func (s *Service) managesTx(ctx context.Context, tx *sql.Tx, p Principal, a account.Account) error {
	if err := s.openTx(ctx, tx, a.WorkspaceID); err != nil {
		return err
	}
	manager := p.UserID
	if p.IsInstance() {
		manager = ""
	}
	err := workspace.ManagesTx(ctx, tx, a.ID, manager)
	switch {
	case errors.Is(err, workspace.ErrNoMailbox):
		return errNoAccount
	case errors.Is(err, workspace.ErrNoGrant):
		return errNoManage
	}
	return err
}

// StartOAuth begins consent again, for an account that needs it: whoever
// manages it may re-authorise it, and the attempt is theirs alone. The first
// authorization of a mailbox that never connected is its link, which the
// link gate (linkgate.go) is asked about first; a re-authorization asks it
// nothing.
func (s *Service) StartOAuth(ctx context.Context, p Principal, id, flowKind string) (*AuthFlow, error) {
	if err := refuseDelegated(p); err != nil {
		return nil, err
	}
	a, err := s.authorizeAccount(ctx, p, auth.ScopeAdmin, id, needManage)
	if err != nil {
		return nil, err
	}
	if !a.UsesOAuth() {
		return nil, E(CodeBadRequest, "this account signs in with a password, not OAuth", nil)
	}
	kind, err := s.chooseFlow(p, a.Provider, flowKind)
	if err != nil {
		return nil, err
	}
	if teamMailbox(a) && s.asksFresh(p) {
		if err := s.fresh(ctx, p, FreshAct{Kind: FreshReauthorize, WorkspaceID: a.WorkspaceID, AccountID: a.ID}); err != nil {
			return nil, err
		}
		// What the answer applied may have taken the mailbox from them: the
		// attempt is started only for someone who still manages it, as its
		// completion asks again before the code is exchanged.
		if _, err := s.authorizeAccount(ctx, p, auth.ScopeAdmin, id, needManage); err != nil {
			return nil, err
		}
	}
	if !a.Connected {
		// A mailbox never authorized is linked at its first authorization;
		// one that connected once is re-authorized, which is no link.
		if err := s.beforeLink(ctx, p, a.WorkspaceID, teamMailbox(a), LinkFirstAuthorization); err != nil {
			return nil, err
		}
	}
	flow, err := s.accounts.StartAuth(ctx, id, kind, p.UserID)
	if errors.Is(err, account.ErrNotProvidersServer) {
		// The mailbox as it stands, not anything this request said.
		return nil, fromMailbox(err)
	}
	if err != nil {
		return nil, fromAccount(err, "starting consent failed")
	}
	return presentFlow(flow), nil
}

// CompleteOAuth finishes consent from the redirect the browser landed on:
// the console's /oauth/return page posting its own address, or a person
// pasting what their address bar ended on.
//
// Everything that decides whether this caller may finish this flow runs
// before the code is exchanged, and none of it consumes the flow. The flow
// must be one this caller started — a consent link sent to somebody else
// cannot be redeemed by whoever sent it — and its account one this caller may
// still administer. Either failing is not_found, like a flow that never
// existed, so a state cannot be probed for.
//
// A state that names no consent of the caller's may name a link at the
// provider they started (links.go), whose return creates its mailbox: its
// key comes with the request then. A consent for a mailbox that exists
// carries none. Either one that linked a mailbox tells the link gate once it
// committed: the link's return here, a mailbox's first authorization from
// the registry, which stores its grant (firstGranted).
func (s *Service) CompleteOAuth(ctx context.Context, p Principal, req CompleteOAuthRequest) (Account, error) {
	if err := refuseDelegated(p); err != nil {
		return Account{}, err
	}
	if err := s.authorize(p, auth.ScopeAdmin); err != nil {
		return Account{}, err
	}
	if strings.TrimSpace(req.RedirectURL) == "" {
		return Account{}, E(CodeBadRequest, "paste the whole address the browser ended on", nil)
	}
	redirect, err := account.ParseRedirect(req.RedirectURL)
	if err != nil {
		return Account{}, E(CodeBadRequest,
			"that is not the address the provider sent the browser back to; paste the whole address", err)
	}
	if redirect.State == "" {
		return Account{}, E(CodeBadRequest, "that address carries no state parameter; paste the whole address", nil)
	}

	pending, err := s.accounts.PendingFlow(ctx, redirect.State, p.UserID)
	if errors.Is(err, account.ErrNotFound) && p.IsSession() {
		// No consent of theirs: a link of theirs, or nothing they may know of.
		link, linkErr := s.accounts.OwnedLink(ctx, redirect.State, p.UserID)
		if linkErr != nil {
			return Account{}, fromLink(linkErr)
		}
		return s.completeLink(ctx, p, redirect, req, link)
	}
	if err != nil {
		return Account{}, fromCompletion(err)
	}
	if req.carriesKey() {
		return Account{}, errLinkKey
	}
	if _, err := s.authorizeAccount(ctx, p, auth.ScopeAdmin, pending.AccountID, needManage); err != nil {
		return Account{}, err
	}

	a, err := s.accounts.CompleteFlow(ctx, redirect, p.UserID)
	if err != nil {
		return Account{}, fromCompletion(err)
	}
	return s.presentDone(ctx, p, workspace.Flags{Manage: true}, a), nil
}

// fromCompletion renders a consent attempt that could not be finished. The
// account already records why; these messages say what to do next.
func fromCompletion(err error) error {
	if known := completionError(err); known != nil {
		return known
	}
	return E(CodeInternal, "completing the authorisation failed", err)
}

// completionError is fromCompletion for the failures a consent and a link at
// the provider share, or nil for any other.
func completionError(err error) error {
	switch {
	case errors.Is(err, account.ErrNotFound), errors.Is(err, account.ErrFlowExpired),
		errors.Is(err, account.ErrOwnerInactive), errors.Is(err, account.ErrStarterLostAccess):
		// A person disabled, or who stopped managing the mailbox,
		// mid-exchange has their attempts dropped, and this one is answered
		// as those are.
		return E(CodeNotFound, "that authorisation attempt is no longer open; start again", err)
	case errors.Is(err, account.ErrConsentDeclined):
		return E(CodeBadRequest, "consent was declined at the provider; start again to connect the account", err)
	case errors.Is(err, account.ErrClientRejected):
		return E(CodeInternal,
			"the provider rejected this server's OAuth client; its operator has to check the configuration", err)
	case errors.Is(err, account.ErrNotConfigured):
		return E(CodeConflict, "the OAuth client this attempt started with is no longer configured here", err)
	case errors.Is(err, account.ErrNoRefreshToken):
		return E(CodeBadRequest,
			"the provider issued no refresh token, so the account would stop within the hour; start again", err)
	case errors.Is(err, account.ErrScopeMissing):
		return E(CodeBadRequest,
			"the provider did not grant access to the mailbox; start again and allow access to email", err)
	case errors.Is(err, account.ErrMailboxRefused):
		return E(CodeBadRequest,
			"the mail server refused this authorization for the mailbox; start again and sign in as "+
				"the address being connected, or check that IMAP is turned on for it", err)
	case errors.Is(err, account.ErrGrantUnproved):
		// Nothing was stored: the account keeps the grant it had, and the
		// person starts again once the mail server answers.
		return &Error{Code: CodeInternal, Message: "upstream: the mail server could not be reached to prove this " +
			"authorization opens the mailbox, so nothing was stored; start again shortly", Retry: grantRetry, Err: err}
	case errors.Is(err, account.ErrExchangeFailed), errors.Is(err, account.ErrProviderRefused):
		return E(CodeBadRequest, "the provider did not accept the authorisation; start again", err)
	default:
		return nil
	}
}

// grantRetry is how long a person waits before starting a consent again
// whose grant the mail server could not be reached to prove, or giving again
// a new password it could not be reached to check.
const grantRetry = 30 * time.Second

// noTimeRetry is how long a person waits before giving a password again when
// what came before its login took the time of both (account.ErrNoTime): no
// server was asked anything, so there is nothing to spare.
const noTimeRetry = 5 * time.Second

// RemoveAccountRequest names the mailbox again, as a guard against removing
// the wrong one: Confirm must repeat its id.
type RemoveAccountRequest struct {
	Confirm string
}

// Removal is what removing a mailbox did.
type Removal struct {
	AccountID string `json:"account_id"`
	// Purged is a mailbox that never connected: deleted for good at once,
	// since nothing was ever stored for it to keep.
	Purged bool `json:"purged"`
	// PurgeAfter is when a kept mailbox is deleted for good, in unix
	// seconds: until then its owners may recover it. Absent when purged.
	PurgeAfter int64 `json:"purge_after,omitempty"`
}

// RemoveAccount removes a mailbox. The request repeats its id in Confirm, or
// nothing is removed.
//
// A removed mailbox is kept for 30 days, with everything it holds, used by
// nothing and found by nobody, and recoverable meanwhile by its workspace's
// owners (RecoverAccount); then it is deleted for good. What keys held on it
// goes at once, and its consent attempts end; every person who read it, but
// whoever removes it, is told with a notice. A mailbox that never connected
// is deleted for good at once instead, with nothing kept.
//
// Who: an owner of its team, for a team mailbox — an admin no longer, but for
// a link of their own that never connected, which they abandon; its person,
// for a personal one; an instance key with the admin scope, for an operator
// mailbox.
func (s *Service) RemoveAccount(ctx context.Context, p Principal, id string, req RemoveAccountRequest) (Removal, error) {
	if err := refuseDelegated(p); err != nil {
		return Removal{}, err
	}
	if req.Confirm != id {
		return Removal{}, E(CodeBadRequest, "removing a mailbox needs its id repeated in confirm; nothing was removed", nil)
	}
	removal, err := s.removeAccount(ctx, p, id, nil)
	if err != nil {
		return Removal{}, err
	}
	out := Removal{AccountID: removal.AccountID, Purged: removal.Purged}
	if !removal.Purged {
		out.PurgeAfter = removal.PurgeAfter.Unix()
	}
	return out, nil
}

// removeAccount is RemoveAccount's act, its id confirmed, for a request an
// extension carries for a person too (req: recorded in the removal's
// write).
func (s *Service) removeAccount(ctx context.Context, p Principal, id string, req *store.Request) (account.Removal, error) {
	a, err := s.authorizeAccount(ctx, p, auth.ScopeAdmin, id, needCard)
	if err != nil {
		return account.Removal{}, err
	}
	removal, err := s.accounts.RemoveFor(ctx, req, id, p.Actor(), func(tx *sql.Tx, neverConnected bool) error {
		return s.mayRemoveTx(ctx, tx, p, a, neverConnected)
	})
	var se *Error
	switch {
	case errors.As(err, &se):
		return account.Removal{}, err
	case requestRefusal(err) != nil:
		return account.Removal{}, requestRefusal(err)
	case errors.Is(err, account.ErrNotFound):
		return account.Removal{}, E(CodeNotFound, "no such account", err)
	case err != nil:
		return account.Removal{}, E(CodeInternal, "removing the account failed", err)
	}
	s.accessChanged()
	if removal.Purged {
		s.log.Info("mailbox that never connected deleted", "account", a.ID, "workspace", a.WorkspaceID, "by", p.Actor())
		s.forgetMoves([]string{a.ID})
		s.compact(ctx)
		return removal, nil
	}
	if len(removal.Told) > 0 {
		s.noticesChanged()
	}
	s.log.Info("mailbox removed; kept until it is recovered or deleted for good", "account", a.ID,
		"workspace", a.WorkspaceID, "by", p.Actor(), "purge_after", removal.PurgeAfter.Unix(), "readers_told", len(removal.Told))
	return removal, nil
}

// mayRemoveTx re-reads, inside the transaction that removes a mailbox, that
// the caller may: an instance key for an operator mailbox (visibility let
// only that reach it), the person of a personal one, an active owner of a
// team's, or, for a link that never connected, the active member who linked
// it.
func (s *Service) mayRemoveTx(ctx context.Context, tx *sql.Tx, p Principal, a account.Account, neverConnected bool) error {
	switch {
	case a.WorkspaceID == workspace.OperatorID:
		if p.IsInstance() {
			return nil
		}
		return errNoAccount
	case p.IsInstance():
		return errNoAccount
	case a.OwnerUserID != "":
		if a.OwnerUserID == p.UserID {
			return nil
		}
		return errNoAccount
	}
	me, err := s.callerTx(ctx, tx, p, a.WorkspaceID)
	var se *Error
	switch {
	case errors.As(err, &se) && se.Code != CodeNotFound:
		// A closed team, or teams withheld: said as such.
		return err
	case err != nil:
		return errNoAccount
	case me.Role == workspace.RoleOwner:
		return nil
	case neverConnected && a.LinkedBy == p.UserID:
		// Nothing was stored for it: abandoning a link of their own that
		// never connected takes nobody anything.
		return nil
	}
	return errRemoveTeamMailbox
}

var errRemoveTeamMailbox = E(CodeNotAuthorized, "only an owner of the team removes its mailboxes", ErrOwnerOnly)

// link is where a new mailbox goes, the check its transaction runs (under
// the context that transaction's write gives it), and the workspace's consent
// to sync it, when the link gives one.
type link struct {
	workspaceID string
	check       func(context.Context, *sql.Tx) error
	consent     store.MailboxConsent
	// team is a link into a team: what asks the freshness hook first.
	team bool
}

// linkInto decides where a new mailbox goes and who may put it there.
//
// A person links into their personal workspace, and into a team they are an
// active owner or admin of: a link puts a mailbox's index in a space the
// team shares, so a member asks one of them. With syncVersion naming the
// current revision of the sync text, a link into a team also gives the
// team's consent to sync it, on the team's behalf; any other revision is
// refused, and none links it with sync off. Nothing is linked into a closed
// team (conflict), nor into any team where teams are withheld
// (not_authorized). An instance key links into the operator workspace only.
// The role is read again inside the transaction that creates the mailbox.
//
// A text that is refused is said first to a session, and to a person signed in
// elsewhere only once their place allows the link.
func (s *Service) linkInto(ctx context.Context, p Principal, workspaceID, syncVersion string) (link, error) {
	syncVersion = strings.TrimSpace(syncVersion)
	if p.IsInstance() {
		switch {
		case workspaceID != "" && workspaceID != workspace.OperatorID:
			return link{}, E(CodeNotAuthorized, "an instance key links mailboxes into the operator workspace only", nil)
		case syncVersion != "":
			return link{}, errSyncVersionNotTeam
		}
		return link{workspaceID: workspaceID}, nil
	}
	if workspaceID == "" {
		if syncVersion != "" {
			return link{}, errSyncVersionNotTeam
		}
		return link{}, nil
	}
	if s.workspaces == nil {
		return link{}, errNoWorkspace
	}
	w, err := s.workspaces.Get(ctx, workspaceID)
	switch {
	case errors.Is(err, workspace.ErrNotFound):
		return link{}, errNoWorkspace
	case err != nil:
		return link{}, E(CodeInternal, "reading the workspace failed", err)
	}
	var consent store.MailboxConsent
	var text error
	switch {
	case syncVersion == "":
	case w.Kind != workspace.KindTeam:
		text = errSyncVersionNotTeam
	case syncVersion != s.consent.Sync:
		text = errNotCurrentText(s.consent.Sync)
	default:
		consent = store.MailboxConsent{At: s.now().Unix(), By: p.Actor(), Version: syncVersion}
	}
	if text != nil && !p.IsDelegated() {
		return link{}, text
	}
	// Under the context it is given, which for the write that creates the
	// mailbox is that write's own, never this request's.
	check := func(ctx context.Context, tx *sql.Tx) error {
		m, err := workspace.MemberTx(ctx, tx, w.ID, p.UserID)
		switch {
		case errors.Is(err, workspace.ErrNotMember):
			return errNoWorkspace
		case err != nil:
			return err
		case !m.Active():
			return errNoWorkspace
		}
		// Nothing is linked into a team where teams are withheld.
		if err := s.teamWithheld(w); err != nil {
			return err
		}
		if w.Kind == workspace.KindTeam && !adminOf(m) {
			return errLinkTeam
		}
		// Nor into a closed team.
		return s.openTx(ctx, tx, w.ID)
	}
	if err := s.precheck(ctx, func(tx *sql.Tx) error { return check(ctx, tx) }); err != nil {
		return link{}, fromWorkspace(err, "reading the workspace failed")
	}
	if text != nil {
		// Not before: a word about the text says that the workspace exists,
		// and whether it is a team.
		return link{}, text
	}
	return link{workspaceID: w.ID, check: check, consent: consent, team: w.Kind == workspace.KindTeam}, nil
}

var errSyncVersionNotTeam = E(CodeBadRequest,
	"sync_consent_version is a team's consent to sync a mailbox linked into it; a personal mailbox syncs under "+
		"its person's own consent, and an operator mailbox is switched on by the operator", nil)

var errLinkTeam = E(CodeNotAuthorized,
	"only an owner or an admin of the team links mailboxes into it; ask one of them", nil)

// ListFolders returns the account's folders with their roles resolved, for a
// caller who may read it.
//
// Once sync has listed the account's folders, the index answers, with its
// counts. Before that — sync not yet consented to, switched off, or not yet
// through its first listing — it asks the server, which is also how a person
// confirms an account works right after authorising it.
func (s *Service) ListFolders(ctx context.Context, p Principal, id string) ([]Folder, error) {
	if err := refuseDelegated(p); err != nil {
		return nil, err
	}
	a, err := s.authorizeAccount(ctx, p, auth.ScopeRead, id, needRead)
	if err != nil {
		return nil, err
	}
	if indexed, err := s.indexedFolders(ctx, a); err != nil || indexed != nil {
		return indexed, err
	}
	if a.State == account.StateNeedsReauth {
		return nil, needsReauth(fmt.Errorf("%w: %s", provider.ErrNeedsReauth, a.StateReason))
	}
	if a.State == account.StatePendingAuth {
		return nil, E(CodeConflict, "this account has not been authorised yet", nil)
	}

	mailbox, err := s.accounts.Mailbox(ctx, id)
	if err != nil {
		return nil, fromMailbox(err)
	}

	listCtx, cancel := ctxWithDeadline(ctx, liveListTimeout)
	defer cancel()

	var (
		folders []provider.Folder
		caps    provider.Caps
		opened  bool
	)
	list := func(ctx context.Context, session provider.Session) error {
		opened = true
		caps = session.Caps()
		// Counters cost nothing extra where the server supports LIST-STATUS,
		// and are worth having the first time someone looks at an account.
		var err error
		folders, err = session.ListFolders(ctx, true)
		return err
	}
	if runner, ok := s.sync.(InteractiveRunner); ok {
		// The engine's connection, so the account stays within its budget.
		err = runner.Interactive(listCtx, id, list)
	} else {
		err = interactiveOnce(listCtx, mailbox, list)
	}
	if err != nil {
		var known *Error
		if errors.As(err, &known) {
			return nil, err
		}
		what := "listing the mailbox's folders failed"
		if !opened {
			what = "opening the mailbox to list its folders failed"
		}
		s.mailboxFailed(a, what, err)
		return nil, fromMailbox(err)
	}

	// As the sync engine reads it: a Gmail mailbox connected as generic IMAP
	// never syncs All Mail, Starred or Important either.
	profile := mailbox.Profile().ForServer(caps, a.IMAPHost)
	out := make([]Folder, 0, len(folders))
	for _, f := range folders {
		role, source := provider.ResolveRole(f, profile, a.FolderOverrides)
		entry := Folder{
			Name:        f.Name,
			DisplayName: displayName(f.Name, f.Delim),
			Role:        string(role),
			RoleSource:  source,
			Selectable:  f.Selectable,
			Synced:      profile.SyncsFolder(f, role),
		}
		if f.Status != nil {
			entry.Messages = f.Status.NumMessages
			entry.Unseen = f.Status.NumUnseen
		}
		out = append(out, entry)
	}
	sort.Slice(out, func(i, j int) bool { return folderLess(out[i], out[j]) })
	return out, nil
}

// mailboxFailed records a failure a person sees because of their mail server.
//
// At warn, not with the transport's debug line for a refused request: the
// person is told only which of seven codes it was, and whoever they ask has
// nothing else to go on. The account and a short class to filter by, this
// server's reading of the failure, and the server's own status line when it
// sent one; the logger masks both.
func (s *Service) mailboxFailed(a account.Account, what string, err error) {
	s.log.Warn(what, "account", a.ID, "provider", a.ProviderName(), "class", provider.Class(err),
		"err", err, "server", provider.ServerReply(err))
}

// indexedFolders is the folder listing from the index, or nil when the
// index cannot answer: sync is off for the account, or has not listed its
// folders yet.
func (s *Service) indexedFolders(ctx context.Context, a account.Account) ([]Folder, error) {
	if s.store == nil {
		return nil, nil
	}
	enabled, err := s.syncEnabled(ctx, a)
	if err != nil || !enabled {
		return nil, err
	}
	listed, err := s.store.FolderListSynced(ctx, a.ID)
	if err != nil {
		return nil, E(CodeInternal, "reading the folder index failed", err)
	}
	if !listed {
		return nil, nil
	}
	rows, err := s.store.Folders(ctx, a.ID)
	if err != nil {
		return nil, E(CodeInternal, "reading the folder index failed", err)
	}
	out := make([]Folder, 0, len(rows))
	for _, f := range rows {
		entry := Folder{
			ID: f.ID, Name: f.Name, DisplayName: f.DisplayName, Role: string(f.Role), RoleSource: f.RoleSource,
			Selectable: f.Selectable, Synced: f.Synced, SyncState: f.SyncState,
		}
		if f.Synced {
			entry.Messages, entry.Unseen = count32(f.LocalCount), count32(f.UnseenCount)
		}
		out = append(out, entry)
	}
	sort.Slice(out, func(i, j int) bool { return folderLess(out[i], out[j]) })
	return out, nil
}

// count32 is a counter as the folder listing shows it.
func count32(n int) uint32 {
	switch {
	case n <= 0:
		return 0
	case uint64(n) > math.MaxUint32:
		return math.MaxUint32
	}
	return uint32(n) //nolint:gosec // G115: bounded above
}

// displayName strips the provider's container prefix, so a person sees "Sent
// Mail" rather than "[Gmail]/Sent Mail".
func displayName(name string, delim rune) string {
	if delim == 0 {
		return name
	}
	if idx := strings.LastIndex(name, string(delim)); idx >= 0 && idx+1 < len(name) {
		return name[idx+1:]
	}
	return name
}

// folderLess orders folders the way a person expects: the inbox, then the
// other roles, then everything else alphabetically.
func folderLess(a, b Folder) bool {
	ra, rb := roleOrder(a.Role), roleOrder(b.Role)
	if ra != rb {
		return ra < rb
	}
	return strings.ToLower(a.Name) < strings.ToLower(b.Name)
}

func roleOrder(role string) int {
	switch provider.FolderRole(role) {
	case provider.RoleInbox:
		return 0
	case provider.RoleSent:
		return 1
	case provider.RoleDrafts:
		return 2
	case provider.RoleArchive, provider.RoleAll:
		return 3
	case provider.RoleJunk:
		return 4
	case provider.RoleTrash:
		return 5
	case provider.RoleNone:
		return 7
	default:
		return 6
	}
}

func parseFlow(s string) (account.FlowKind, error) {
	switch account.FlowKind(s) {
	case account.FlowLoopback, account.FlowPasted, account.FlowDevice, account.FlowWeb:
		return account.FlowKind(s), nil
	default:
		return "", Ef(CodeBadRequest, nil, "unknown flow %q (want web, loopback, pasted or device)", s)
	}
}

// fromAccount maps a registry failure onto the transport vocabulary. Anything
// it does not recognise is internal, with a fixed message: the registry's own
// text can quote a database constraint. A refusal this layer wrote — the check
// a link runs again inside the transaction that creates the mailbox — goes
// through unchanged.
func fromAccount(err error, what string) error {
	var se *Error
	switch {
	case errors.As(err, &se):
		return err
	case errors.Is(err, account.ErrNoWorkspace), errors.Is(err, workspace.ErrNotMember):
		// The workspace, or the linker's place in it, went while the
		// request ran: what the check above would have said.
		return E(CodeNotFound, "no such workspace", err)
	case errors.Is(err, account.ErrNotFound):
		return E(CodeNotFound, "no such account", err)
	case errors.Is(err, account.ErrRemovedDuplicate):
		return errRemovedDuplicate(err)
	case errors.Is(err, account.ErrDuplicate):
		// Generic on purpose: the address may be connected by someone else,
		// and whose it is is not this caller's business.
		return E(CodeConflict, "that address is already connected", err)
	case errors.Is(err, account.ErrOwnerInactive):
		// Switched off while the request ran: the answer a revoked session
		// gets, which is what the transport's re-check will say anyway.
		return E(CodeUnauthorized, "the session has ended; sign in again", err)
	case errors.Is(err, provider.ErrNeedsReauth):
		return needsReauth(err)
	case errors.Is(err, account.ErrNotConfigured):
		return E(CodeConflict, "no OAuth client is configured for that provider on this server", err)
	case errors.Is(err, account.ErrFlowUnavailable):
		return E(CodeBadRequest, "that consent flow is not available on this server", err)
	case errors.Is(err, account.ErrNotOAuth):
		return E(CodeBadRequest, "this account signs in with a password, not OAuth", err)
	case errors.Is(err, account.ErrPrivateHost):
		return E(CodeBadRequest,
			"that mail server is on a loopback, private or link-local network, which this server does not connect to", err)
	case errors.Is(err, account.ErrNotProvidersServer):
		return E(CodeBadRequest,
			"an account authorised at its provider connects only to the provider's own mail servers; "+
				"imap_host and smtp_host cannot name others", err)
	case errors.Is(err, account.ErrLoginRefused):
		return E(CodeBadRequest, "the mail server refused that address and password", err)
	case errors.Is(err, account.ErrIMAPOff):
		// bad_request, as a refusal is, never a conflict: here that says the
		// address is connected already.
		return E(CodeBadRequest, "the mail server says IMAP is turned off for this address; turn it on in the "+
			"mailbox's own settings, then connect it again", err)
	case errors.Is(err, account.ErrUnreachable):
		return E(CodeBadRequest, "the mail server could not be reached; check the host names and ports", err)
	case errors.Is(err, account.ErrNoTime):
		return &Error{Code: CodeInternal, Message: "too little time was left to check that password with its mail " +
			"server, so nothing was added; try again shortly", Retry: noTimeRetry, Err: err}
	case errors.Is(err, account.ErrClientRejected):
		return E(CodeInternal,
			"the provider rejected this server's OAuth client; its operator has to check the configuration", err)
	case errors.Is(err, account.ErrOperatorKey):
		return errOperatorKey
	default:
		// The mailbox key the link writes, refused in its transaction.
		return fromKeys(err, what)
	}
}

// fromMailbox renders a failure to reach an account's mailbox: the provider's
// own vocabulary, plus the two ways this server's configuration can be the
// cause.
func fromMailbox(err error) error {
	switch {
	case errors.Is(err, netguard.ErrPrivateAddress):
		return E(CodeConflict,
			"the account's mail server is on a loopback, private or link-local network, which this server does not connect to", err)
	case errors.Is(err, account.ErrNotConfigured):
		return E(CodeConflict,
			"the OAuth client that authorised this account is not configured here; re-authorise it", err)
	case errors.Is(err, account.ErrNotProvidersServer):
		return E(CodeConflict,
			"this account names a mail server that is not its provider's, so its authorisation is not sent there; "+
				"remove the account and add it again without naming servers", err)
	case errors.Is(err, account.ErrClientRejected):
		return E(CodeInternal,
			"the provider rejected this server's OAuth client; its operator has to check the configuration", err)
	case errors.Is(err, account.ErrNoCredentials):
		// An OAuth account whose first consent was declined, refused or
		// abandoned: in error, with no grant ever stored. Nothing about the
		// mail server is wrong, and nothing is for anyone but the person to
		// fix by authorising it.
		return E(CodeConflict, "this account has not been authorised yet", err)
	default:
		return fromProvider(err)
	}
}

func presentAccount(a account.Account) Account {
	out := Account{
		ID: a.ID, WorkspaceID: a.WorkspaceID, Email: a.Email, DisplayName: a.DisplayName,
		Provider: a.ProviderName(), AuthKind: a.AuthKind,
		State: string(a.State), StateReason: a.StateReason,
		SyncTier: a.SyncTierResolved, SaveSentCopy: a.SaveSentCopy,
		LastError: a.LastError, PasswordRefused: a.PasswordRefused(), Connected: a.Connected,
	}
	if !a.LastOKAt.IsZero() {
		out.LastOKAt = a.LastOKAt.Unix()
	}
	if !a.CreatedAt.IsZero() {
		out.CreatedAt = a.CreatedAt.Unix()
	}
	return out
}

func presentFlow(f *account.AuthFlow) *AuthFlow {
	if f == nil {
		return nil
	}
	out := &AuthFlow{
		Flow:    string(f.Kind),
		AuthURL: f.AuthURL, State: f.State,
		UserCode: f.UserCode, VerificationURI: f.VerificationURI,
	}
	if !f.ExpiresAt.IsZero() {
		out.ExpiresAt = f.ExpiresAt.Unix()
	}
	return out
}

// interactiveOnce opens an interactive connection for one call and logs it
// out after.
func interactiveOnce(ctx context.Context, mailbox provider.Mailbox, fn func(context.Context, provider.Session) error) error {
	session, err := mailbox.Open(ctx, provider.RoleInteractive)
	if err != nil {
		return err
	}
	//nolint:errcheck // the call either succeeded or already failed
	defer func() { _ = session.Close() }()
	return fn(ctx, session)
}
