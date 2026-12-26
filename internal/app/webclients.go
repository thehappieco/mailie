package app

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/thehappieco/mailie/internal/account"
	"github.com/thehappieco/mailie/internal/config"
	"github.com/thehappieco/mailie/internal/obs"
	"github.com/thehappieco/mailie/internal/provider"
	"github.com/thehappieco/mailie/internal/secrets"
)

// webClient is one of the core's own confidential OAuth clients, as this
// start found it.
type webClient struct {
	kind   provider.Kind
	config config.OAuthClient
	// ref is what its secret is sealed for, and variable the one that names
	// its file (secrets.OAuthClient; config.OAuthClient.SecretSealed).
	ref      string
	variable string

	// secret is the client's: the environment's, or its envelope's once that
	// opened. Empty while unopened is set.
	secret string
	// unopened is why the envelope did not open.
	unopened error
}

// clientWaits are how long the daemon waits around a sealed client secret
// that did not open.
type clientWaits struct {
	// open bounds one try, the key service's own retries included.
	open time.Duration
	// first is the wait before the first later try, doubling up to longest.
	first, longest time.Duration
	// say is how often a client still unopened is said again.
	say time.Duration
}

var defaultClientWaits = clientWaits{
	open: 10 * time.Second, first: 5 * time.Second, longest: 5 * time.Minute, say: time.Hour,
}

// openWebClients is the core's web clients, each with its secret: the
// environment's, or, for one that is sealed, what its envelope opens to.
//
// The caller has just opened the send-hash root with the same sealer, so the
// key service works, and nothing about one client's envelope stops the start:
// a refusal here is about that envelope or that purpose alone, and must not
// take every mailbox and every sign-in down with it. The client is then held
// unusable (account.OAuthClient.Unusable), and said so (say).
func openWebClients(ctx context.Context, sealer secrets.Sealer, cfg config.Config, waits clientWaits, log *slog.Logger) []*webClient {
	clients := []*webClient{
		{
			kind: provider.KindGmail, config: cfg.GoogleWeb,
			ref: GoogleWebClientRef, variable: "MAIL_GOOGLE_WEB_CLIENT_SECRET_SEALED",
		},
		{
			kind: provider.KindMicrosoft, config: cfg.MicrosoftWeb,
			ref: MicrosoftWebClientRef, variable: "MAIL_MICROSOFT_WEB_CLIENT_SECRET_SEALED",
		},
	}
	for _, c := range clients {
		c.secret = c.config.ClientSecret
		if c.config.Configured() && c.config.SecretSealed != "" {
			c.open(ctx, sealer, cfg.CredentialsDir, waits)
			if c.unopened != nil {
				c.say(log)
			}
		}
	}
	return clients
}

// open tries the client's envelope once.
func (c *webClient) open(ctx context.Context, sealer secrets.Sealer, dir string, waits clientWaits) {
	tryCtx, cancel := context.WithTimeout(ctx, waits.open)
	defer cancel()
	secret, err := openClientSecret(tryCtx, sealer, dir, c.config.SecretSealed, c.ref)
	if err == nil && len(secret) == 0 {
		// Nothing seals an empty one, and asked with one the provider would
		// refuse every refresh.
		err = ErrNoEnvelope
	}
	c.secret, c.unopened = string(secret), err
	clear(secret)
}

// registered is the client as the account registry takes it.
func (c *webClient) registered() account.OAuthClient {
	return account.OAuthClient{
		ClientID: c.config.ClientID, ClientSecret: c.secret, Tenant: c.config.Tenant, Unusable: c.unopened != nil,
	}
}

// say logs, at error, that the client's sealed secret has not opened: the
// variable, its file's name, a reason of a closed list, and whether the
// daemon goes on trying. Never the error itself, in which a key service
// names its key and this server's role.
func (c *webClient) say(log *slog.Logger) {
	attrs := []any{
		"client", account.WebClientName(c.kind), "variable", c.variable, "file", c.config.SecretSealed,
		"reason", unopenedReason(c.unopened),
	}
	if code := serviceCode(c.unopened); code != "" {
		attrs = append(attrs, "service_code", code)
	}
	if ClientSecretLost(c.unopened) {
		log.Error("an OAuth client's sealed secret does not open: no consent of it starts, and its mailboxes stop "+
			"once the access tokens they hold end, until it is sealed again and the daemon restarted", attrs...)
		return
	}
	log.Error("an OAuth client's sealed secret could not be opened yet: no consent of it starts, and its mailboxes "+
		"stop once the access tokens they hold end, until it opens; the daemon goes on trying", attrs...)
}

// unopenedReason is why an envelope did not open, as a log says it: no file,
// or not one (no_envelope); an envelope of the key service's that was sealed
// under another key or MAIL_ENV, or for something else (sealed_elsewhere);
// one that is damaged, or no envelope at all (does_not_open); or a key
// service that refused or did not answer (key_service).
func unopenedReason(err error) string {
	switch {
	case errors.Is(err, ErrNoEnvelope):
		return "no_envelope"
	case errors.Is(err, secrets.ErrSealedElsewhere):
		return "sealed_elsewhere"
	case secrets.DoesNotOpen(err):
		return "does_not_open"
	default:
		return "key_service"
	}
}

// serviceCode is the error code a key service answered with
// (AccessDeniedException, ThrottlingException), read through the interface
// the SDK's errors have, so that a refusal can be told from no answer; empty
// for anything that is not one word of letters.
func serviceCode(err error) string {
	var coded interface{ ErrorCode() string }
	if !errors.As(err, &coded) {
		return ""
	}
	code := coded.ErrorCode()
	if code == "" || len(code) > 64 {
		return ""
	}
	for _, r := range code {
		if (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') {
			return ""
		}
	}
	return code
}

// tend follows the client for the daemon's life: a secret that has not
// opened is tried again, unless trying changes nothing (ClientSecretLost),
// and said hourly; once it opens, the registry gets it. The provider is then
// asked to take the client (Registry.ProveWebClient). It returns once there
// is nothing left to do, or ctx ends.
func (c *webClient) tend(ctx context.Context, sealer secrets.Sealer, dir string, accounts *account.Registry,
	waits clientWaits, log *slog.Logger,
) {
	if c.unopened != nil {
		if !c.awaitOpen(ctx, sealer, dir, waits, log) {
			return
		}
		accounts.OpenWebClient(c.kind, c.secret)
	}
	accounts.ProveWebClient(ctx, c.kind)
}

// awaitOpen tries the client's envelope until it opens, and reports whether
// it did before ctx ended.
func (c *webClient) awaitOpen(ctx context.Context, sealer secrets.Sealer, dir string, waits clientWaits, log *slog.Logger) bool {
	said := time.NewTicker(waits.say)
	defer said.Stop()
	wait := waits.first
	again := time.NewTimer(wait)
	defer again.Stop()
	for {
		var retry <-chan time.Time
		if !ClientSecretLost(c.unopened) {
			retry = again.C
		}
		select {
		case <-ctx.Done():
			return false
		case <-said.C:
			c.say(log)
		case <-retry:
			c.open(ctx, sealer, dir, waits)
			if c.unopened == nil {
				log.Info("an OAuth client's sealed secret opened; the client is usable again",
					"client", account.WebClientName(c.kind))
				return true
			}
			if ClientSecretLost(c.unopened) && ctx.Err() == nil {
				// The key service answers now, and refuses the envelope: a
				// different thing to act on than the last line said.
				c.say(log)
			}
			wait = min(2*wait, waits.longest)
			again.Reset(wait)
		}
	}
}

// tendWebClients runs tend for each client, and returns what stops them all
// and waits for them: a refresh's token is stored, and the registry and the
// database still open, before the daemon closes them.
func tendWebClients(ctx context.Context, clients []*webClient, sealer secrets.Sealer, dir string,
	accounts *account.Registry, waits clientWaits, log *slog.Logger,
) (stop func()) {
	ctx, cancel := context.WithCancel(ctx)
	var running sync.WaitGroup
	for _, c := range clients {
		running.Go(func() { c.tend(ctx, sealer, dir, accounts, waits, log) })
	}
	return func() {
		cancel()
		running.Wait()
	}
}

// watchWebClients serves where each web client stands
// (obs.Metrics.WatchOAuthClients).
func watchWebClients(metrics *obs.Metrics, accounts *account.Registry) error {
	states := make([]string, 0, len(account.WebClientStates()))
	for _, s := range account.WebClientStates() {
		states = append(states, string(s))
	}
	return metrics.WatchOAuthClients(states, func() map[string]string {
		now := map[string]string{}
		for _, kind := range []provider.Kind{provider.KindGmail, provider.KindMicrosoft} {
			now[account.WebClientName(kind)] = string(accounts.WebClientState(kind))
		}
		return now
	})
}
