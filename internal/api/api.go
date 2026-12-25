// Package api serves the REST surface, the event stream and the webhook
// registry.
//
// It is an adapter: it parses transport input, calls one service method and
// renders the result. The routing is the standard library's ServeMux with Go
// 1.22 method-and-path patterns, and each package mounts its own routes, so
// the set of endpoints can be read in one place without a framework's
// indirection in the way.
package api

import (
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/thehappieco/mailie/internal/auth"
	"github.com/thehappieco/mailie/internal/obs"
	"github.com/thehappieco/mailie/internal/ratelimit"
	"github.com/thehappieco/mailie/internal/service"
)

// Handler owns the REST routes.
type Handler struct {
	Service *service.Service
	// Limits meters bearer traffic: every request spends from its address,
	// and only failed authentications spend from the tight bucket, so polling
	// with a good credential is never throttled and guessing one is.
	Limits *ratelimit.Auth
	// SignInLimits meters sign-in, sign-up, password changes, recovery and
	// step-up, where every attempt is a guess at a person's secret and costs
	// an Argon2id derivation, and the challenge.
	SignInLimits *ratelimit.Auth
	Metrics      *obs.Metrics
	Log          *slog.Logger
	// AdminAPI exposes the key-management routes. Off by default: keys are
	// issued from the command line, and an endpoint that mints credentials
	// should not answer by accident.
	AdminAPI bool
	// EventPing is how often an idle event stream sends a keep-alive and
	// re-checks its credential. Zero is 15 seconds.
	EventPing time.Duration
	// DownloadStall is how long a download may go without the client taking
	// a byte before it is abandoned, and its spooled file removed. Zero is
	// one minute.
	DownloadStall time.Duration
	// Version is reported by the health probe.
	Version string
	// Started is when the daemon came up.
	Started time.Time
}

// Mount registers the routes on mux.
func (h *Handler) Mount(mux *http.ServeMux) {
	// Unauthenticated, and deliberately uninformative: enough for a process
	// supervisor to see the daemon is alive, nothing about which accounts
	// exist or whether any of them is failing.
	mux.Handle("GET /v1/healthz", h.public(opts(), h.healthz))

	// Signing in is the other way in without a credential, which is why it
	// has its own, much tighter limits. The password never comes: the
	// browser derives an auth key under what the challenge answers
	// (docs/key-scheme.md section 12). The upgrade's one password in clear
	// (/v1/auth/upgrade/login and /enrol) left in the release after the one
	// that brought the key scheme: its routes are not found now.
	mux.Handle("POST /v1/auth/challenge", h.public(opts(), h.challenge))
	mux.Handle("POST /v1/auth/login", h.public(opts(), h.signIn))
	mux.Handle("POST /v1/auth/signup/open", h.public(opts(), h.openSignUp))
	mux.Handle("POST /v1/auth/signup", h.public(opts(), h.signUp))
	mux.Handle("POST /v1/auth/reset/open", h.public(opts(), h.openReset))
	mux.Handle("POST /v1/auth/reset", h.public(opts(), h.completeReset))
	mux.Handle("POST /v1/auth/recover/open", h.public(opts(), h.openRecovery))
	mux.Handle("POST /v1/auth/recover/finish", h.public(opts(), h.finishRecovery))
	// The rest of /v1/auth is for a signed-in person. The scope named here
	// admits any credential; the service refuses keys, so the answer says
	// why rather than only that.
	mux.Handle("GET /v1/auth/me", h.authenticated(auth.ScopeRead, opts(), h.me))
	mux.Handle("POST /v1/auth/logout", h.authenticated(auth.ScopeRead, opts(), h.signOut))
	mux.Handle("POST /v1/auth/password/begin", h.authenticated(auth.ScopeRead, opts(), h.beginPasswordChange))
	mux.Handle("POST /v1/auth/password/finish", h.authenticated(auth.ScopeRead, opts(), h.finishPasswordChange))
	mux.Handle("POST /v1/auth/recovery", h.authenticated(auth.ScopeRead, opts(), h.replaceRecovery))
	mux.Handle("POST /v1/auth/stepup", h.authenticated(auth.ScopeRead, opts(), h.stepUp))
	mux.Handle("PUT /v1/auth/profile", h.authenticated(auth.ScopeRead, opts(), h.updateProfile))
	mux.Handle("POST /v1/users/invites", h.authenticated(auth.ScopeAdmin, opts(), h.createInvite))
	// A team invite, accepted by a person who already has an account here.
	mux.Handle("POST /v1/auth/invites/accept", h.authenticated(auth.ScopeRead, opts(), h.acceptInvite))
	// Closing a person's account, for the operator. The address is in the
	// body rather than the path, so no access log along the way records it.
	// Deleting cascades through everything indexed for their mailboxes,
	// which is given a minute.
	mux.Handle("POST /v1/users/disable", h.authenticated(auth.ScopeAdmin, opts(), h.disableUser))
	mux.Handle("POST /v1/users/delete",
		h.authenticated(auth.ScopeAdmin, opts().withTimeout(60*time.Second), h.deleteUser))

	// Workspaces: the ones the caller belongs to, any key included; and,
	// for a person signed in or the operator, administering a team — its
	// name, members and invites — and who holds what on its mailboxes.
	mux.Handle("GET /v1/workspaces", h.authenticated(auth.ScopeRead, opts(), h.listWorkspaces))
	mux.Handle("POST /v1/workspaces", h.authenticated(auth.ScopeAdmin, opts(), h.createWorkspace))
	mux.Handle("PATCH /v1/workspaces/{id}", h.authenticated(auth.ScopeAdmin, opts(), h.renameWorkspace))
	// Closing a local team, and reopening it, for the operator alone: no
	// person closes one. Nothing in a closed team is used until it reopens.
	mux.Handle("POST /v1/workspaces/{id}/close", h.authenticated(auth.ScopeAdmin, opts(), h.closeWorkspace))
	mux.Handle("POST /v1/workspaces/{id}/reopen", h.authenticated(auth.ScopeAdmin, opts(), h.reopenWorkspace))
	mux.Handle("GET /v1/workspaces/{id}/members", h.authenticated(auth.ScopeRead, opts(), h.listMembers))
	mux.Handle("PATCH /v1/workspaces/{id}/members/{user}", h.authenticated(auth.ScopeAdmin, opts(), h.setMember))
	mux.Handle("DELETE /v1/workspaces/{id}/members/{user}", h.authenticated(auth.ScopeAdmin, opts(), h.removeMember))
	mux.Handle("GET /v1/workspaces/{id}/invites", h.authenticated(auth.ScopeRead, opts(), h.listTeamInvites))
	mux.Handle("POST /v1/workspaces/{id}/invites", h.authenticated(auth.ScopeAdmin, opts(), h.createTeamInvite))
	mux.Handle("DELETE /v1/workspaces/{id}/invites/{invite}", h.authenticated(auth.ScopeAdmin, opts(), h.revokeTeamInvite))
	mux.Handle("GET /v1/workspaces/{id}/access", h.authenticated(auth.ScopeRead, opts(), h.accessDirectory))
	// A workspace's API keys: created, listed and revoked by its owners and
	// admins signed in, who also give and take each key's mailboxes, and
	// list its sends. The scope admits any credential; the service refuses
	// a key, so no key mints, sees or changes another.
	mux.Handle("GET /v1/workspaces/{id}/apikeys", h.authenticated(auth.ScopeRead, opts(), h.listWorkspaceKeys))
	mux.Handle("POST /v1/workspaces/{id}/apikeys", h.authenticated(auth.ScopeRead, opts(), h.createWorkspaceKey))
	mux.Handle("DELETE /v1/workspaces/{id}/apikeys/{prefix}", h.authenticated(auth.ScopeRead, opts(), h.revokeWorkspaceKey))
	mux.Handle("PUT /v1/workspaces/{id}/apikeys/{prefix}/accounts/{account}",
		h.authenticated(auth.ScopeRead, opts(), h.setKeyAccess))
	mux.Handle("DELETE /v1/workspaces/{id}/apikeys/{prefix}/accounts/{account}",
		h.authenticated(auth.ScopeRead, opts(), h.revokeKeyAccess))
	mux.Handle("GET /v1/workspaces/{id}/apikeys/{prefix}/sends", h.authenticated(auth.ScopeRead, opts(), h.listKeySends))
	mux.Handle("PUT /v1/accounts/{id}/access/{user}", h.authenticated(auth.ScopeAdmin, opts(), h.setAccess))
	mux.Handle("DELETE /v1/accounts/{id}/access/{user}", h.authenticated(auth.ScopeAdmin, opts(), h.revokeAccess))
	// A mailbox's key (docs/key-scheme.md sections 8, 9 and 12.11 to 12.15):
	// what a person's console reads to seal and open grants, the first key
	// of a mailbox that has none, a personal mailbox's next one, and the key
	// handed to a member who holds read without it. The scope admits any
	// credential; the service refuses a key, which seals and opens nothing.
	mux.Handle("GET /v1/accounts/{id}/mailbox-key", h.authenticated(auth.ScopeRead, opts(), h.mailboxKey))
	mux.Handle("POST /v1/accounts/{id}/mailbox-key", h.authenticated(auth.ScopeRead, opts(), h.writeFirstKey))
	mux.Handle("PUT /v1/accounts/{id}/mailbox-key", h.authenticated(auth.ScopeRead, opts(), h.writeNewKey))
	mux.Handle("PUT /v1/accounts/{id}/grants/{user}", h.authenticated(auth.ScopeRead, opts(), h.supplyKey))

	mux.Handle("GET /v1/providers", h.authenticated(auth.ScopeRead, opts(), h.providers))
	mux.Handle("GET /v1/accounts", h.authenticated(auth.ScopeRead, opts(), h.listAccounts))
	mux.Handle("GET /v1/accounts/{id}", h.authenticated(auth.ScopeRead, opts(), h.getAccount))
	// Renaming a mailbox is whoever manages it; never a key's.
	mux.Handle("PATCH /v1/accounts/{id}", h.authenticated(auth.ScopeAdmin, opts(), h.renameAccount))
	// Adding a password account logs in to its server first, which is given
	// thirty seconds of its own.
	mux.Handle("POST /v1/accounts", h.authenticated(auth.ScopeAdmin, opts().withTimeout(45*time.Second), h.addAccount))
	// Giving a password mailbox its new password logs in with it once, as
	// adding one does.
	mux.Handle("PUT /v1/accounts/{id}/password",
		h.authenticated(auth.ScopeAdmin, opts().withTimeout(45*time.Second), h.replacePassword))
	// Removing a mailbox repeats its id in ?confirm=, or nothing is removed.
	// It answers what it did: the mailbox kept 30 days, until when, or, for
	// one that never connected, deleted for good at once.
	mux.Handle("DELETE /v1/accounts/{id}", h.authenticated(auth.ScopeAdmin, opts(), h.removeAccount))
	// A removed mailbox, for its workspace's owners and the operator:
	// listed, recovered within its 30 days, or deleted for good, which
	// repeats its id and compacts what held its index, given two minutes as
	// switching sync off is.
	mux.Handle("GET /v1/workspaces/{id}/removed-mailboxes", h.authenticated(auth.ScopeAdmin, opts(), h.listRemovedMailboxes))
	mux.Handle("POST /v1/accounts/{id}/recover", h.authenticated(auth.ScopeAdmin, opts(), h.recoverAccount))
	mux.Handle("POST /v1/accounts/{id}/purge",
		h.authenticated(auth.ScopeAdmin, opts().withTimeout(150*time.Second), h.purgeAccount))
	mux.Handle("POST /v1/accounts/{id}/oauth/start", h.authenticated(auth.ScopeAdmin, opts(), h.startOAuth))
	// A link at the provider: a person signed in connects a Gmail or
	// Microsoft mailbox whose address the provider names once they chose the
	// account on its page. Its start carries no address and no key; its
	// return is the callback below, with the mailbox's key; its starter, and
	// nobody else, reads how it stands while it finishes or after an answer
	// that never arrived. Beside the callback: under /v1/accounts/{id} a GET
	// of …/links/{id} would overlap a mailbox's own routes.
	mux.Handle("POST /v1/accounts/oauth/links", h.authenticated(auth.ScopeAdmin, opts(), h.startLink))
	mux.Handle("GET /v1/accounts/oauth/links/{id}", h.authenticated(auth.ScopeRead, opts(), h.getLink))
	// The exchange behind a callback runs detached for up to forty seconds, so
	// the code survives a caller that gives up; a link's return asks who may
	// finish it for up to twenty more first. The route outlasts both, so the
	// caller that waits hears how it ended instead of a timeout.
	mux.Handle("POST /v1/accounts/oauth/callback",
		h.authenticated(auth.ScopeAdmin, opts().withTimeout(callbackTimeout), h.completeOAuth))
	// Listing folders talks to the mail server, so it gets a longer deadline
	// than a database read.
	mux.Handle("GET /v1/accounts/{id}/folders",
		h.authenticated(auth.ScopeRead, opts().withTimeout(60*time.Second), h.listFolders))
	// Whom the mailbox writes to, for a person addressing a message: read from
	// the index, and refused to a key by the service.
	mux.Handle("GET /v1/accounts/{id}/correspondents", h.authenticated(auth.ScopeRead, opts(), h.correspondents))

	// Mail: a search of the index, and a message read from its mail server
	// on request, never kept. A search reads the database; a message's body
	// is fetched from the server; an attachment or an original is fetched
	// whole before it is sent, and may be large.
	mux.Handle("GET /v1/messages", h.authenticated(auth.ScopeRead, opts(), h.searchMessages))
	mux.Handle("GET /v1/messages/{id}",
		h.authenticated(auth.ScopeRead, opts().withTimeout(messageTimeout), h.getMessage))
	mux.Handle("GET /v1/messages/{id}/raw",
		h.authenticated(auth.ScopeRead, opts().withTimeout(downloadTimeout), h.getRaw))
	mux.Handle("GET /v1/messages/{id}/attachments/{path}",
		h.authenticated(auth.ScopeRead, opts().withTimeout(downloadTimeout), h.getAttachment))
	// Changing messages on their mail server, when someone who may act on
	// the mailbox asks and has allowed it: the write scope, and the default
	// thirty seconds and 64 KiB, which a hundred ids fit in many times over.
	mux.Handle("PATCH /v1/messages/{id}", h.authenticated(auth.ScopeWrite, opts(), h.patchMessage))
	mux.Handle("POST /v1/messages/flags", h.authenticated(auth.ScopeWrite, opts(), h.setFlags))
	mux.Handle("POST /v1/messages/move", h.authenticated(auth.ScopeWrite, opts(), h.moveMessages))
	mux.Handle("POST /v1/messages/trash", h.authenticated(auth.ScopeWrite, opts(), h.trashMessages))

	// Consent to sync is the signed-in person's own: the scope admits any
	// credential, and the service refuses a key's attempt to give or take
	// it back. Withdrawing deletes everything indexed for the person's
	// mailboxes and compacts what held it, which is given two minutes.
	mux.Handle("GET /v1/me/sync-consent", h.authenticated(auth.ScopeRead, opts(), h.syncConsent))
	mux.Handle("POST /v1/me/sync-consent", h.authenticated(auth.ScopeRead, opts(), h.grantSyncConsent))
	mux.Handle("DELETE /v1/me/sync-consent",
		h.authenticated(auth.ScopeRead, opts().withTimeout(150*time.Second), h.withdrawSyncConsent))
	// Consent to actions, like consent to sync: the person's own, given and
	// taken back only by them signed in. Withdrawing deletes nothing.
	mux.Handle("GET /v1/me/actions-consent", h.authenticated(auth.ScopeRead, opts(), h.actionsConsent))
	mux.Handle("POST /v1/me/actions-consent", h.authenticated(auth.ScopeRead, opts(), h.grantActionsConsent))
	mux.Handle("DELETE /v1/me/actions-consent", h.authenticated(auth.ScopeRead, opts(), h.withdrawActionsConsent))
	// Consent to sending, like the other two: the person's own, given and
	// taken back only by them signed in. Withdrawing deletes nothing.
	mux.Handle("GET /v1/me/send-consent", h.authenticated(auth.ScopeRead, opts(), h.sendConsent))
	mux.Handle("POST /v1/me/send-consent", h.authenticated(auth.ScopeRead, opts(), h.grantSendConsent))
	mux.Handle("DELETE /v1/me/send-consent", h.authenticated(auth.ScopeRead, opts(), h.withdrawSendConsent))
	// Sending: the send scope, a body as large as the largest message a
	// provider accepts with its attachments, and three minutes, which the
	// in-request retries of a server that says "later" fit in. The status
	// of a send is a database read.
	mux.Handle("POST /v1/messages/send", h.authenticated(auth.ScopeSend,
		opts().withTimeout(service.SendTimeout).withMaxBody(service.SendBodyLimit()), h.sendMessage))
	mux.Handle("GET /v1/sends/{key}", h.authenticated(auth.ScopeSend, opts(), h.sendStatus))
	// The API keys the person signed in created, in every workspace: listed
	// and revoked by them. A key is created in a workspace (above): POST
	// here answers 400 and says so. The scope admits any credential; the
	// service refuses a key.
	mux.Handle("GET /v1/me/apikeys", h.authenticated(auth.ScopeRead, opts(), h.listMyAPIKeys))
	mux.Handle("POST /v1/me/apikeys", h.authenticated(auth.ScopeRead, opts(), h.createMyAPIKey))
	mux.Handle("DELETE /v1/me/apikeys/{prefix}", h.authenticated(auth.ScopeRead, opts(), h.revokeMyAPIKey))
	// What the caller's mailboxes take up in the index, a database read;
	// the size of the whole database only for the operator (an unrestricted
	// instance key with the admin scope).
	mux.Handle("GET /v1/me/storage", h.authenticated(auth.ScopeRead, opts(), h.storage))
	// The person's notices: a mailbox they read removed, or a team mailbox's
	// sync turned off, until they dismiss them, a recovery withdraws them or
	// the journal's 90 days are over. The scope admits any
	// credential; the service refuses a key, which has none.
	mux.Handle("GET /v1/me/notices", h.authenticated(auth.ScopeRead, opts(), h.listNotices))
	mux.Handle("DELETE /v1/me/notices/{id}", h.authenticated(auth.ScopeRead, opts(), h.dismissNotice))
	mux.Handle("GET /v1/accounts/{id}/sync", h.authenticated(auth.ScopeRead, opts(), h.syncStatus))
	mux.Handle("POST /v1/accounts/{id}/sync", h.authenticated(auth.ScopeWrite, opts(), h.triggerSync))
	// A mailbox's own consent to sync: a team mailbox's, which its owners
	// and admins give or withdraw on the team's behalf, and an operator
	// mailbox's switch. Switching off deletes its index, as withdrawing
	// consent does. Switching on lifts the operator's hold of a personal
	// mailbox, by its person, and never ends a pause: …/sync/resume does.
	// With removed_only, only a removed mailbox's kept index goes: one
	// recovered since is a conflict, nothing of it turned off.
	mux.Handle("PUT /v1/accounts/{id}/sync",
		h.authenticated(auth.ScopeAdmin, opts().withTimeout(150*time.Second), h.setMailboxSync))
	// The operator's turn-off of any mailbox's sync, in any workspace, live
	// or removed, which deletes its index and tells its readers, as
	// switching off does: for an erasure asked of the operator, or a mailbox
	// being abused. Only an unrestricted instance admin key; the service
	// refuses everyone else.
	mux.Handle("POST /v1/accounts/{id}/sync/stop",
		h.authenticated(auth.ScopeAdmin, opts().withTimeout(150*time.Second), h.stopMailboxSync))
	// The operator's hold of a key an extension's issuer made, by its
	// selector, and its release: for a key that leaked, until its issuer
	// revokes it. Only an unrestricted instance admin key; the service
	// refuses everyone else.
	mux.Handle("PUT /v1/issued-keys/{selector}/hold", h.authenticated(auth.ScopeAdmin, opts(), h.holdIssuedKey))
	mux.Handle("DELETE /v1/issued-keys/{selector}/hold", h.authenticated(auth.ScopeAdmin, opts(), h.releaseIssuedKey))
	// A mailbox's sync paused, its index kept, and resumed, by its person, a
	// team's owners and admins, or the operator for an operator mailbox; the
	// service decides who (PauseMailboxSync). A team mailbox's resume names
	// the sync text it agrees to, as turning it on does.
	mux.Handle("POST /v1/accounts/{id}/sync/pause", h.authenticated(auth.ScopeAdmin, opts(), h.pauseMailboxSync))
	mux.Handle("POST /v1/accounts/{id}/sync/resume", h.authenticated(auth.ScopeAdmin, opts(), h.resumeMailboxSync))

	// The event stream has no route timeout: it lasts as long as the client
	// stays. The long poll's is the longest wait it accepts, plus room to
	// answer.
	mux.Handle("GET /v1/events", h.authenticated(auth.ScopeRead, opts().withTimeout(0), h.streamEvents))
	mux.Handle("GET /v1/events/wait",
		h.authenticated(auth.ScopeRead, opts().withTimeout(service.MaxWait+5*time.Second), h.waitForEvents))

	if h.AdminAPI {
		mux.Handle("GET /v1/apikeys", h.authenticated(auth.ScopeAdmin, opts(), h.listAPIKeys))
		mux.Handle("POST /v1/apikeys", h.authenticated(auth.ScopeAdmin, opts(), h.createAPIKey))
		mux.Handle("DELETE /v1/apikeys/{prefix}", h.authenticated(auth.ScopeAdmin, opts(), h.revokeAPIKey))
	}
}

type healthResponse struct {
	Status  string `json:"status"`
	Version string `json:"version,omitempty"`
	Uptime  int64  `json:"uptime_seconds"`
}

func (h *Handler) healthz(q *request) {
	uptime := int64(0)
	if !h.Started.IsZero() {
		uptime = int64(time.Since(h.Started).Seconds())
	}
	q.write(http.StatusOK, healthResponse{Status: "ok", Version: h.Version, Uptime: uptime})
}

func (h *Handler) listAccounts(q *request) {
	params, err := q.query("workspace")
	if err != nil {
		q.fail(err)
		return
	}
	accounts, err := h.Service.ListAccounts(q.ctx(), q.principal, params["workspace"])
	if err != nil {
		q.fail(err)
		return
	}
	q.finish(http.StatusOK, accounts)
}

func (h *Handler) getAccount(q *request) {
	if _, err := q.query(); err != nil {
		q.fail(err)
		return
	}
	a, err := h.Service.GetAccount(q.ctx(), q.principal, q.r.PathValue("id"))
	if err != nil {
		q.fail(err)
		return
	}
	q.finish(http.StatusOK, a)
}

func (h *Handler) renameAccount(q *request) {
	var req service.RenameAccountRequest
	if err := q.decode(&req); err != nil {
		q.fail(err)
		return
	}
	a, err := h.Service.RenameAccount(q.ctx(), q.principal, q.r.PathValue("id"), req)
	if err != nil {
		q.fail(err)
		return
	}
	q.finish(http.StatusOK, a)
}

func (h *Handler) replacePassword(q *request) {
	var req service.ReplacePasswordRequest
	if err := q.decode(&req); err != nil {
		q.fail(err)
		return
	}
	a, err := h.Service.ReplacePassword(q.ctx(), q.principal, q.r.PathValue("id"), req)
	if err != nil {
		q.fail(err)
		return
	}
	q.finish(http.StatusOK, a)
}

func (h *Handler) addAccount(q *request) {
	var req service.AddAccountRequest
	if err := q.decode(&req); err != nil {
		q.fail(err)
		return
	}
	result, err := h.Service.AddAccount(q.ctx(), q.principal, req)
	if err != nil {
		q.fail(err)
		return
	}
	q.finish(http.StatusCreated, result)
}

func (h *Handler) removeAccount(q *request) {
	params, err := q.query("confirm")
	if err != nil {
		q.fail(err)
		return
	}
	removal, err := h.Service.RemoveAccount(q.ctx(), q.principal, q.r.PathValue("id"),
		service.RemoveAccountRequest{Confirm: params["confirm"]})
	if err != nil {
		q.fail(err)
		return
	}
	q.finish(http.StatusOK, removal)
}

type startOAuthRequest struct {
	Flow string `json:"flow,omitempty"`
}

func (h *Handler) startOAuth(q *request) {
	var req startOAuthRequest
	// The body is optional: the default flow is the common one.
	if err := q.decodeOptional(&req); err != nil {
		q.fail(err)
		return
	}
	flow, err := h.Service.StartOAuth(q.ctx(), q.principal, q.r.PathValue("id"), req.Flow)
	if err != nil {
		q.fail(err)
		return
	}
	q.finish(http.StatusOK, flow)
}

// callbackTimeout is how long POST /v1/accounts/oauth/callback waits: a
// link's checks before its code is taken (twenty seconds at most), its take
// (account.LinkTakeTimeout, five), its finish (account.FinishTimeout,
// forty), and five to answer.
const callbackTimeout = 70 * time.Second

func (h *Handler) completeOAuth(q *request) {
	var req service.CompleteOAuthRequest
	if err := q.decode(&req); err != nil {
		q.fail(err)
		return
	}
	a, err := h.Service.CompleteOAuth(q.ctx(), q.principal, req)
	if err != nil {
		q.fail(err)
		return
	}
	q.finish(http.StatusOK, a)
}

func (h *Handler) startLink(q *request) {
	var req service.LinkRequest
	if err := q.decode(&req); err != nil {
		q.fail(err)
		return
	}
	started, err := h.Service.StartLink(q.ctx(), q.principal, req)
	if err != nil {
		q.fail(err)
		return
	}
	q.finish(http.StatusCreated, started)
}

func (h *Handler) getLink(q *request) {
	if _, err := q.query(); err != nil {
		q.fail(err)
		return
	}
	link, err := h.Service.GetLink(q.ctx(), q.principal, q.r.PathValue("id"))
	if err != nil {
		q.fail(err)
		return
	}
	q.finish(http.StatusOK, link)
}

func (h *Handler) listFolders(q *request) {
	if _, err := q.query(); err != nil {
		q.fail(err)
		return
	}
	folders, err := h.Service.ListFolders(q.ctx(), q.principal, q.r.PathValue("id"))
	if err != nil {
		q.fail(err)
		return
	}
	q.finish(http.StatusOK, folders)
}

func (h *Handler) listAPIKeys(q *request) {
	if _, err := q.query(); err != nil {
		q.fail(err)
		return
	}
	keys, err := h.Service.ListAPIKeys(q.ctx(), q.principal)
	if err != nil {
		q.fail(err)
		return
	}
	q.finish(http.StatusOK, keys)
}

func (h *Handler) createAPIKey(q *request) {
	var req service.CreateAPIKeyRequest
	if err := q.decode(&req); err != nil {
		q.fail(err)
		return
	}
	created, err := h.Service.CreateAPIKey(q.ctx(), q.principal, req)
	if err != nil {
		q.fail(err)
		return
	}
	q.finish(http.StatusCreated, created)
}

func (h *Handler) revokeAPIKey(q *request) {
	if _, err := q.query(); err != nil {
		q.fail(err)
		return
	}
	if err := h.Service.RevokeAPIKey(q.ctx(), q.principal, q.r.PathValue("prefix")); err != nil {
		q.fail(err)
		return
	}
	q.finish(http.StatusNoContent, nil)
}

// holdIssuedKey serves PUT /v1/issued-keys/{selector}/hold: the operator's
// hold of a key its issuer made. It takes no body, or an empty one, and
// answers 204.
func (h *Handler) holdIssuedKey(q *request) {
	if err := q.decodeOptional(&struct{}{}); err != nil {
		q.fail(err)
		return
	}
	if err := h.Service.HoldIssuedKey(q.ctx(), q.principal, q.r.PathValue("selector")); err != nil {
		q.fail(err)
		return
	}
	q.finish(http.StatusNoContent, nil)
}

// releaseIssuedKey serves DELETE /v1/issued-keys/{selector}/hold: the
// operator's hold lifted, and nothing else. It answers 204.
func (h *Handler) releaseIssuedKey(q *request) {
	if _, err := q.query(); err != nil {
		q.fail(err)
		return
	}
	if err := h.Service.ReleaseIssuedKey(q.ctx(), q.principal, q.r.PathValue("selector")); err != nil {
		q.fail(err)
		return
	}
	q.finish(http.StatusNoContent, nil)
}

func (h *Handler) observe(route, method string, status int, took time.Duration) {
	if h.Metrics == nil {
		return
	}
	h.Metrics.HTTPRequests.WithLabelValues(route, method, strconv.Itoa(status)).Inc()
	h.Metrics.HTTPDuration.WithLabelValues(route).Observe(took.Seconds())
}

func (h *Handler) metricAuthFailure(reason string) {
	if h.Metrics == nil {
		return
	}
	h.Metrics.AuthFailures.WithLabelValues(reason).Inc()
}
