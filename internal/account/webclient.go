package account

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/thehappieco/mailie/internal/provider"
	"github.com/thehappieco/mailie/internal/secrets"
	"github.com/thehappieco/mailie/internal/store"
)

// The web clients' secrets: one that opens after the registry was built, and
// the proof that the provider takes each.
//
// A restart alone does not show that a new secret works: the access tokens
// stored before it stay good for up to an hour. So the daemon proves each
// configured web client once per start, by refreshing one mailbox's token at
// once, and every later answer of the provider's keeps what it says true.

// WebClientState is where a provider's web client stands in this daemon.
type WebClientState string

const (
	// WebClientUnset is no client configured.
	WebClientUnset WebClientState = "unset"
	// WebClientUnopened is a client whose sealed secret has not opened
	// (OAuthClient.Unusable).
	WebClientUnopened WebClientState = "unopened"
	// WebClientUnproved is a client the provider has not answered yet.
	WebClientUnproved WebClientState = "unproved"
	// WebClientProved is a client the provider took at its last answer.
	WebClientProved WebClientState = "proved"
	// WebClientRejected is a client the provider refused at its last answer:
	// a secret that is wrong, or was deleted there.
	WebClientRejected WebClientState = "rejected"
	// WebClientNoMailbox is a client that works or does not, and no mailbox
	// here to tell with, none at all or none of its own: the first one
	// connected, or authorized again, does.
	WebClientNoMailbox WebClientState = "no_mailbox"
)

// WebClientStates is every state a web client can be in, in the order a
// report lists them.
func WebClientStates() []WebClientState {
	return []WebClientState{
		WebClientUnset, WebClientUnopened, WebClientUnproved, WebClientProved, WebClientRejected, WebClientNoMailbox,
	}
}

// WebClientName is what logs and metrics call a provider's web client; empty
// for a provider with none.
func WebClientName(kind provider.Kind) string {
	switch kind {
	case provider.KindGmail:
		return "google_web"
	case provider.KindMicrosoft:
		return "microsoft_web"
	}
	return ""
}

// startingState is where a client stands when the registry is built.
func startingState(client OAuthClient) WebClientState {
	switch {
	case client.ClientID == "":
		return WebClientUnset
	case client.Unusable:
		return WebClientUnopened
	default:
		return WebClientUnproved
	}
}

// WebClientState is where a provider's web client stands now.
func (r *Registry) WebClientState(kind provider.Kind) WebClientState {
	r.mu.Lock()
	defer r.mu.Unlock()
	if state, ok := r.webStates[kind]; ok {
		return state
	}
	return WebClientUnset
}

// webClient is a provider's web client, for a caller holding mu; nil for a
// provider with none.
func (r *Registry) webClient(kind provider.Kind) *OAuthClient {
	switch kind {
	case provider.KindGmail:
		return &r.googleWeb
	case provider.KindMicrosoft:
		return &r.microsoftWeb
	}
	return nil
}

// OpenWebClient gives a provider's web client the secret that did not open
// when the registry was built (OAuthClient.Unusable): consents start again,
// and every token source already built for the client, which holds a copy of
// its configuration, refreshes with the secret from its next use. Nothing is
// asked of the provider here (ProveWebClient). A client that is not unusable
// stays as it is.
func (r *Registry) OpenWebClient(kind provider.Kind, secret string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	client := r.webClient(kind)
	if client == nil || !client.Unusable {
		return
	}
	client.ClientSecret, client.Unusable = secret, false
	r.webStates[kind] = WebClientUnproved
	for _, source := range r.sources {
		if source.kind == kind {
			source.open(secret)
		}
	}
}

// hearWebClient records what an answer of the provider's says of its web
// client, and logs a change of it, with nothing of whose token it was. A
// token source calls it holding its own lock, so mu is never held while
// waiting for a source.
func (r *Registry) hearWebClient(kind provider.Kind, state WebClientState) {
	r.mu.Lock()
	previous := r.webStates[kind]
	changed := previous != state && previous != WebClientUnset && previous != WebClientUnopened
	if changed {
		r.webStates[kind] = state
	}
	r.mu.Unlock()
	switch {
	case !changed:
	case state == WebClientRejected:
		r.log.Error("the identity provider refuses this server's OAuth client: no mailbox of it refreshes until its "+
			"secret is right", "client", WebClientName(kind), "state", string(state))
	default:
		r.log.Info("the identity provider takes this server's OAuth client",
			"client", WebClientName(kind), "state", string(state))
	}
}

// hearExchange records what a code's exchange under one of a provider's
// clients says of the web client: a first mailbox's consent is the only
// proof a client with no mailbox gets. A token that came is a client taken,
// whatever was missing from it.
func (r *Registry) hearExchange(kind provider.Kind, client string, err error) {
	if client != ClientWeb {
		return
	}
	switch {
	case err == nil, errors.Is(err, ErrScopeMissing), errors.Is(err, ErrNoRefreshToken):
		r.hearWebClient(kind, WebClientProved)
	case errors.Is(err, ErrClientRejected):
		r.hearWebClient(kind, WebClientRejected)
	}
}

// proofDeadGrants is how many mailboxes whose own grant turns out to have
// ended a proof goes through before it leaves the rest alone.
const proofDeadGrants = 3

// proofWaits are the waits before a proof the provider gave no answer to is
// tried again; after the last, the ordinary refreshes are left to tell.
var proofWaits = []time.Duration{10 * time.Second, 30 * time.Second}

// ProveWebClient shows whether the provider takes its web client, and
// returns where the client stands then: it refreshes, at once, the token of
// one live, active mailbox connected through it. The refreshed token is
// stored as any refresh's is, and a failure leaves the mailbox its access
// token and, unless its own grant ended, its state. Where one's grant ended,
// another is asked, proofDeadGrants at most; where one's is an earlier Google
// client's (errAnotherClients), another is asked however many there are of
// those, each a request that ends nothing. Without an answer it tries again
// after proofWaits, never asking again a mailbox that spoke for its own grant.
// It does nothing for a client that is unset or unopened, or that a refresh
// already told of. It blocks: the daemon runs it in the background, once per
// start and once after a secret that opened late.
func (r *Registry) ProveWebClient(ctx context.Context, kind provider.Kind) WebClientState {
	proof := webProof{told: map[string]bool{}}
	for attempt := 0; r.WebClientState(kind) == WebClientUnproved; attempt++ {
		if r.tryProof(ctx, kind, &proof) || attempt == len(r.proofWaits) {
			break
		}
		wait := time.NewTimer(r.proofWaits[attempt])
		select {
		case <-ctx.Done():
			wait.Stop()
			return r.WebClientState(kind)
		case <-wait.C:
		}
	}
	state := r.WebClientState(kind)
	if ctx.Err() != nil {
		return state
	}
	switch state {
	case WebClientUnproved:
		r.log.Warn("could not show whether the identity provider takes this server's OAuth client; the next "+
			"refresh of a mailbox will", "client", WebClientName(kind), "state", string(state))
	case WebClientNoMailbox:
		r.log.Info("no mailbox here can show whether the identity provider takes this server's OAuth client; the "+
			"first one connected, or authorized again, will", "client", WebClientName(kind), "state", string(state))
	default:
		// Said when it was heard (hearWebClient), or by whoever holds the
		// secret that has not opened.
	}
	return state
}

// webProof is what one proof has learned, across its tries.
type webProof struct {
	// told are the mailboxes that answered for their own grant alone, and
	// have nothing more to say of the client.
	told map[string]bool
	// ended is how many of them had a grant that ended.
	ended int
}

// tryProof asks the provider once, and reports whether there is nothing left
// to ask for; false is no answer, worth trying again.
func (r *Registry) tryProof(ctx context.Context, kind provider.Kind, proof *webProof) bool {
	ids, err := r.repo.provable(ctx, kind)
	if err != nil {
		r.log.Warn("could not list the mailboxes an OAuth client is proved with",
			"client", WebClientName(kind), "err", err)
		return false
	}
	left := false
	for _, id := range ids {
		if r.WebClientState(kind) != WebClientUnproved {
			// Another refresh told of the client meanwhile.
			return true
		}
		if proof.told[id] {
			continue
		}
		if proof.ended == proofDeadGrants {
			left = true
			break
		}
		err := r.proveWith(ctx, id)
		switch {
		case errors.Is(err, errAnotherClients):
			proof.told[id] = true
		case err == nil, errors.Is(err, ErrClientRejected):
			return true
		case errors.Is(err, provider.ErrNeedsReauth):
			proof.told[id] = true
			proof.ended++
		case errors.Is(err, errRetired), errors.Is(err, ErrNotFound):
			// Removed, or authorized again, meanwhile: another's turn.
		case secrets.DoesNotOpen(err), errors.Is(err, ErrNoCredentials):
			// Its stored token opens for nobody: it tells nothing here.
			left = true
		default:
			return false
		}
	}
	if !left {
		r.mu.Lock()
		defer r.mu.Unlock()
		// A consent finished meanwhile may have told more.
		if r.webStates[kind] == WebClientUnproved {
			r.webStates[kind] = WebClientNoMailbox
		}
	}
	return true
}

// proveWith refreshes one mailbox's token now, through the source every use
// of the mailbox shares.
func (r *Registry) proveWith(ctx context.Context, accountID string) error {
	// Built as for any use of it, and dialled by nothing.
	if _, err := r.Mailbox(ctx, accountID); err != nil {
		return err
	}
	r.mu.Lock()
	source := r.sources[accountID]
	r.mu.Unlock()
	if source == nil {
		return errRetired
	}
	return source.prove(ctx)
}

// provable lists the mailboxes a provider's web client may be proved with:
// live, active, connected through it, and in no closed or withheld team,
// whose mailboxes nothing uses. The ones that sync come first, whose next
// refresh is minutes away in any case; oldest first otherwise.
func (r *Repository) provable(ctx context.Context, kind provider.Kind) ([]string, error) {
	where, args := Visibility{All: true, NoTeams: r.store.TeamsWithheld()}.clause()
	//nolint:gosec // G202: clause and the fragment are built from constants alone; the values are arguments
	rows, err := r.store.Reader().QueryContext(ctx, `SELECT accounts.id FROM accounts WHERE `+where+`
		   AND accounts.provider = ? AND accounts.oauth_client = ? AND accounts.auth_kind = 'oauth2'
		   AND accounts.state = ? AND `+store.OpenWorkspaceSQL("accounts.workspace_id")+`
		   AND EXISTS (SELECT 1 FROM credentials c WHERE c.account_id = accounts.id AND c.field = 'oauth_token')
		 ORDER BY accounts.created_at, accounts.id`,
		append(args, string(kind), ClientWeb, string(StateActive))...)
	if err != nil {
		return nil, fmt.Errorf("account: list a web client's mailboxes: %w", err)
	}
	//nolint:errcheck // read-only query
	defer func() { _ = rows.Close() }()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("account: list a web client's mailboxes: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("account: list a web client's mailboxes: %w", err)
	}
	syncing, err := r.store.SyncEligibleAccounts(ctx)
	if err != nil {
		return nil, err
	}
	first := make(map[string]bool, len(syncing))
	for _, id := range syncing {
		first[id] = true
	}
	slices.SortStableFunc(ids, func(a, b string) int {
		switch {
		case first[a] == first[b]:
			return 0
		case first[a]:
			return -1
		default:
			return 1
		}
	})
	return ids, nil
}
