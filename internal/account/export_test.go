package account

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"testing"
	"time"

	"golang.org/x/oauth2"

	"github.com/thehappieco/mailie/internal/provider"
)

// Test seams for the unexported machinery.
//
// In the package's own test file rather than exported for real: a token source
// built outside the registry would not be kept alive for the account's
// lifetime, which is the one thing about it that matters.

// NewTokenSourceForTest builds a token source directly.
func NewTokenSourceForTest(ctx context.Context, accountID string, config *oauth2.Config, token *oauth2.Token, store TokenStore) provider.TokenSource {
	return newTokenSource(ctx, accountID, config, token, store)
}

// ConfigForTest builds a provider's OAuth configuration for its installed
// client.
func ConfigForTest(kind provider.Kind, client OAuthClient, redirect string) (*oauth2.Config, error) {
	return configFor(kind, client, ClientInstalled, redirect, false)
}

// AuthURLForTest renders the URL a person would be sent to.
func AuthURLForTest(t *testing.T, kind provider.Kind, client OAuthClient, redirect, state string) string {
	t.Helper()
	return authURL(t, kind, client, ClientInstalled, redirect, state, "", false)
}

// ReauthURLForTest renders the URL a person authorizing loginHint again, or
// linking it by its address, is sent to with the web client.
func ReauthURLForTest(t *testing.T, kind provider.Kind, client OAuthClient, redirect, state, loginHint string) string {
	t.Helper()
	return authURL(t, kind, client, ClientWeb, redirect, state, loginHint, false)
}

// LinkAuthURLForTest renders the URL a link at the provider sends a person
// to, with the web client.
func LinkAuthURLForTest(t *testing.T, kind provider.Kind, client OAuthClient, redirect, state string) string {
	t.Helper()
	return authURL(t, kind, client, ClientWeb, redirect, state, "", true)
}

func authURL(t *testing.T, kind provider.Kind, client OAuthClient, which, redirect, state, loginHint string, identify bool) string {
	t.Helper()
	config, err := configFor(kind, client, which, redirect, identify)
	if err != nil {
		t.Fatalf("configFor: %v", err)
	}
	flow, err := startAuthCode(kind, config, state, loginHint, identify)
	if err != nil {
		t.Fatalf("startAuthCode: %v", err)
	}
	return flow.AuthURL
}

// LinkIdentity is what a link at the provider learns from an ID token.
type LinkIdentity = linkIdentity

// IdentityForTest is what an ID token names for a link at the provider of
// kind under client, at now.
func IdentityForTest(kind provider.Kind, client OAuthClient, idToken any, now time.Time) (LinkIdentity, error) {
	token := (&oauth2.Token{AccessToken: "access", RefreshToken: "refresh"}).WithExtra(map[string]any{"id_token": idToken})
	return identityOf(kind, client, token, now)
}

// LinkTakeTimeoutForTest shortens how long a link's return waits to take its
// link, so a test need not hold the writer for LinkTakeTimeout.
func (r *Registry) LinkTakeTimeoutForTest(d time.Duration) {
	r.linkTakeTimeout = d
}

// ProofWaitsForTest sets the waits between a proof's tries, so a test need
// not wait them out.
func (r *Registry) ProofWaitsForTest(waits ...time.Duration) {
	r.proofWaits = waits
}

// RefusalForTest is the error a redirect carrying error=code stands for, and
// the state_reason a flow ended by it leaves on the account.
func RefusalForTest(code, description string) (reason string, err error) {
	err = Redirect{Error: code, ErrorDescription: description}.refusal()
	return failureReason(err), err
}

// RedirectForTest makes every IMAP connection to from dial to instead, so an
// in-process server can stand in for a provider whose servers cannot be
// overridden. Call it before the registry is used.
func (r *Registry) RedirectForTest(from, to string) {
	if r.redirect == nil {
		r.redirect = map[string]string{}
	}
	r.redirect[from] = to
}

// ScopeCheckForTest runs the check every code exchange makes on the scope a
// token response reports, for a provider's installed client, and returns the
// state_reason a consent it refuses leaves behind.
func ScopeCheckForTest(t *testing.T, kind provider.Kind, extra map[string]any) (reason string, err error) {
	t.Helper()
	return scopeCheck(t, kind, extra, false)
}

// LinkScopeCheckForTest is ScopeCheckForTest for a link at the provider,
// which asks for the account's address too.
func LinkScopeCheckForTest(t *testing.T, kind provider.Kind, extra map[string]any) (reason string, err error) {
	t.Helper()
	return scopeCheck(t, kind, extra, true)
}

func scopeCheck(t *testing.T, kind provider.Kind, extra map[string]any, identify bool) (reason string, err error) {
	t.Helper()
	config, cerr := configFor(kind, OAuthClient{ClientID: "client"}, ClientInstalled, "", identify)
	if cerr != nil {
		t.Fatalf("configFor: %v", cerr)
	}
	token := (&oauth2.Token{AccessToken: "access", RefreshToken: "refresh"}).WithExtra(extra)
	err = checkGrantedScopes(token, config.Scopes)
	if err == nil {
		return "", nil
	}
	return failureReason(err), err
}

// ListVisibleAndRemovedMeanwhileForTest is ListVisibleAndRemoved with
// meanwhile run between its two reads.
func ListVisibleAndRemovedMeanwhileForTest(ctx context.Context, r *Repository, v Visibility, scope RemovedScope,
	meanwhile func(),
) ([]Account, []RemovedAccount, error) {
	return r.listVisibleAndRemoved(ctx, v, scope, meanwhile)
}

// FinishForTest ends a flow whose row has been taken under ctx itself, where
// CompleteFlow detaches from its caller.
func FinishForTest(ctx context.Context, r *Registry, pending PendingFlow, rd Redirect) (Account, error) {
	return r.finish(ctx, pending, rd)
}

// PersistTimeoutForTest is what proving a login leaves of its caller's time to
// store what it proved.
const PersistTimeoutForTest = persistTimeout

// LeastLoginForTest is the least time a password's login is begun with.
const LeastLoginForTest = leastLogin

// StoreGrantForTest stores what a consent of owner's produced for a, as a
// flow's finish does once the grant was proved, under ctx itself.
func StoreGrantForTest(ctx context.Context, r *Registry, a Account, token *oauth2.Token, owner string) error {
	return r.storeGrant(ctx, a, token, ClientWeb, owner)
}

// ListenAndCloseForTest opens an attempt's listener and closes it at once, as
// for an attempt that ended before anything ran for it, and returns the
// address its browser would have come back to.
func ListenAndCloseForTest(kind provider.Kind) (string, error) {
	listener, err := listenLoopback(kind, "/oauth/callback", "state", slog.New(slog.DiscardHandler))
	if err != nil {
		return "", err
	}
	return listener.listener.Addr().String(), listener.Close()
}

// PanicAtLoopbackForTest opens an attempt's listener over log and has a
// handler of it panic with said, which net/http complains of.
func PanicAtLoopbackForTest(ctx context.Context, log *slog.Logger, said string) (err error) {
	listener, err := listenLoopback(provider.KindGmail, "/oauth/callback", "state", log)
	if err != nil {
		return err
	}
	//nolint:contextcheck // Close bounds its own shutdown
	defer func() { err = errors.Join(err, listener.Close()) }()
	mux, ok := listener.server.Handler.(*http.ServeMux)
	if !ok {
		return errors.New("account: the listener's handler is no mux")
	}
	mux.HandleFunc("/panics", func(http.ResponseWriter, *http.Request) { panic(said) })
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://"+listener.listener.Addr().String()+"/panics", http.NoBody)
	if err != nil {
		return err
	}
	if resp, err := http.DefaultClient.Do(req); err == nil {
		_ = resp.Body.Close()
		return errors.New("account: the listener answered a handler that panicked")
	}
	return nil
}
