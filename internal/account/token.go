package account

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/oauth2"

	"github.com/thehappieco/mailie/internal/provider"
)

// refreshWindow is how early a token is replaced.
//
// Five minutes rather than the library's ten seconds, because Gmail ends an
// IMAP session at roughly the moment its token expires: authenticating with a
// token that has four minutes left buys a connection that dies in four
// minutes, and reconnecting costs one of the fifteen the account is allowed.
const refreshWindow = 5 * time.Minute

// TokenStore persists an account's OAuth token.
type TokenStore interface {
	SaveToken(ctx context.Context, accountID string, token *oauth2.Token) error
	// MarkNeedsReauth records that the grant is gone, so the account stops
	// and the API can say why.
	MarkNeedsReauth(ctx context.Context, accountID, reason string) error
}

// tokenSource keeps one account's access token fresh and persists what it is
// given.
//
// Two things make this more than a wrapper around oauth2.ReuseTokenSource:
//
//   - Microsoft returns a new refresh token on every refresh, and does not
//     revoke the old one immediately. A daemon that does not write the new one
//     down therefore works fine until it restarts, and then cannot
//     authenticate at all — weeks later, with no obvious cause. So the token
//     is persisted synchronously, before it is handed out, rather than in the
//     background where a crash could lose it.
//
//   - A server can refuse a token the library still considers valid: clock
//     skew, an early server-side expiry, a grant revoked and restored.
//     Invalidate forces the next call to refresh, which is what lets a
//     rejected login recover instead of parking the account.
type tokenSource struct {
	accountID string
	config    *oauth2.Config
	store     TokenStore
	// ctx outlives any request: oauth2 uses the context it was given at
	// construction for every later refresh, so a request context here would
	// make every refresh fail with "context canceled" once that request
	// ended.
	ctx context.Context

	mu      sync.Mutex
	current *oauth2.Token
	inner   oauth2.TokenSource
	// held is the token inner was last built around or last returned. It
	// parts from current after an Invalidate, whose copy has no access
	// token, and after a refreshed token that could not be stored: a source
	// built again around it, once its client's secret opened, forgets
	// neither.
	held *oauth2.Token
	// unusable is a client whose sealed secret has not opened
	// (OAuthClient.Unusable): held's access token is used until it ends, and
	// the provider is asked nothing. It ends with the secret handed over in
	// opened.
	unusable bool

	// kind is the provider whose web client this source's grant came from,
	// empty for any other client's, and heard what is told of every answer
	// the provider gives that client (Registry.hearWebClient). Set before
	// the source is shared.
	kind  provider.Kind
	heard func(provider.Kind, WebClientState)

	// opened is a client secret that opened after this source was built
	// (Registry.OpenWebClient), taken under mu at the next use: handed over
	// without mu, which a refresh holds while the provider answers.
	opened atomic.Pointer[string]

	// retired is set once the account stops using this source's grant — a
	// new consent replaced it, the mail server refused it, the account was
	// removed. A connection still opening with it may use what it refreshes,
	// but nothing it learns is written over what the account holds now: not
	// a refreshed token, and not a dead grant.
	retired atomic.Bool
}

var _ provider.TokenSource = (*tokenSource)(nil)

// newTokenSource builds a source for one account.
func newTokenSource(ctx context.Context, accountID string, config *oauth2.Config, token *oauth2.Token, store TokenStore) *tokenSource {
	s := &tokenSource{accountID: accountID, config: config, store: store, ctx: directly(ctx), current: token}
	s.rebuild(token)
	return s
}

// rebuild makes inner a source that starts from token, held from now on.
func (s *tokenSource) rebuild(token *oauth2.Token) {
	s.held = token
	s.inner = oauth2.ReuseTokenSourceWithExpiry(token, s.config.TokenSource(s.ctx, token), refreshWindow)
}

// open hands over the client's secret, which opened after the source was
// built. It never waits: see opened.
func (s *tokenSource) open(secret string) { s.opened.Store(&secret) }

// takeOpened takes a secret handed over since the last use: the client is
// usable, and the next refresh is made with it. Called under mu.
func (s *tokenSource) takeOpened() {
	secret := s.opened.Swap(nil)
	if secret == nil {
		return
	}
	config := *s.config
	config.ClientSecret = *secret
	s.config, s.unusable = &config, false
	s.rebuild(s.held)
}

// persistTimeout bounds writing a refreshed token down: sealing it, which a
// sealer may do by calling a key service, and the write itself. The context
// SaveToken gets is the one the sealer sees.
const persistTimeout = 10 * time.Second

// Token returns a valid access token, refreshing and persisting as needed.
func (s *tokenSource) Token(ctx context.Context) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.takeOpened()
	if s.unusable {
		return s.withoutClient()
	}

	token, err := s.inner.Token()
	if err != nil {
		return "", s.classifyRefresh(ctx, err)
	}
	// A new pointer means the library refreshed: the provider took this
	// client.
	if token != s.held {
		s.held = token
		s.hear(WebClientProved)
	}
	if err := s.keep(ctx, token); err != nil {
		return "", err
	}
	return token.AccessToken, nil
}

// keep stores token if it is not the one the account holds, a refresh token
// that rotated with it included, before anybody is handed it. Called under
// mu.
func (s *tokenSource) keep(ctx context.Context, token *oauth2.Token) error {
	if s.current != nil && token.AccessToken == s.current.AccessToken && token.RefreshToken == s.current.RefreshToken {
		return nil
	}
	if s.retired.Load() {
		s.current = token
		return nil
	}
	// Detached from the caller's context on purpose. By the time this
	// runs the provider has already rotated the token: the old refresh
	// token is spent, and the new one exists only in memory. A cancelled
	// request must not be able to discard it — that loses the account,
	// silently, until the next restart.
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), persistTimeout)
	defer cancel()
	if err := s.store.SaveToken(writeCtx, s.accountID, token); err != nil {
		return fmt.Errorf("account: persist refreshed token: %w", err)
	}
	s.current = token
	return nil
}

// expiryMargin is how long an access token must still last to be handed out
// while no other can be asked for: the library's own margin, not
// refreshWindow, which is for choosing to refresh early.
const expiryMargin = 10 * time.Second

// withoutClient is Token while the client's secret has not opened: the access
// token held, until it ends, and after that the answer a rejected client
// gets, temporary and written nowhere, with the provider asked nothing. A
// token the mail server refused (Invalidate) is not handed out again: a
// second refusal would read as the grant's end.
func (s *tokenSource) withoutClient() (string, error) {
	if t := s.held; t != nil && t.AccessToken != "" && (t.Expiry.IsZero() || time.Until(t.Expiry) > expiryMargin) {
		return t.AccessToken, nil
	}
	return "", fmt.Errorf("%w: %w: %s", provider.ErrTemporary, ErrClientRejected, notOpened)
}

// notOpened is why a client is unusable, in the errors that refuse to use it.
const notOpened = "its sealed secret has not opened"

// errRetired is a source whose grant the account stopped using.
var errRetired = errors.New("account: the account no longer uses that authorization")

// errAnotherClients is a refresh Google refused because another client was
// given the grant: a mailbox never authorized again since this server's client
// was replaced by another registration. It goes with ErrClientRejected, as
// every refusal that is not the grant's end does, and says nothing of whether
// Google takes the client (ofAnotherClient).
var errAnotherClients = errors.New("account: the authorization was given to another OAuth client")

// proveTimeout bounds one proof's request to the provider: no caller waits
// for it, but every use of the mailbox's token does meanwhile.
const proveTimeout = 15 * time.Second

// prove refreshes now, whatever the access token held is still worth, to
// show that the provider takes this source's client. A refreshed token is
// stored and handed out from then on exactly as Token's are. A failure leaves
// the access token held in use, and is classified, and written, as an
// ordinary refresh's is (classifyRefresh). A source already retired asks
// nothing (errRetired).
func (s *tokenSource) prove(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.retired.Load() || s.current == nil {
		return errRetired
	}
	s.takeOpened()
	if s.unusable {
		return fmt.Errorf("%w: %w: %s", provider.ErrTemporary, ErrClientRejected, notOpened)
	}
	askCtx, cancel := context.WithTimeout(ctx, proveTimeout)
	defer cancel()
	token, err := s.config.TokenSource(directly(askCtx), stale(s.held)).Token()
	if err != nil {
		return s.classifyRefresh(ctx, err)
	}
	s.rebuild(token)
	s.hear(WebClientProved)
	return s.keep(ctx, token)
}

// hear tells the registry what the provider's answer says of the web client;
// nothing for another client's source, or one nobody listens to.
func (s *tokenSource) hear(state WebClientState) {
	if s.heard != nil && s.kind != "" {
		s.heard(s.kind, state)
	}
}

// retire stops the source writing to the account; see retired.
func (s *tokenSource) retire() { s.retired.Store(true) }

// Invalidate discards the cached access token.
//
// It rebuilds the inner source around a copy whose access token is empty and
// whose expiry is in the past, because oauth2 has no way to say "refresh now":
// asking a ReuseTokenSource for a token it believes is still valid returns the
// same one, and the retry after a rejected login would present exactly the
// credential that was just refused.
func (s *tokenSource) Invalidate() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.current == nil {
		return
	}
	s.takeOpened()
	s.rebuild(stale(s.current))
}

// stale is token without its access token and long expired: what a source is
// built around to refresh at once.
func stale(token *oauth2.Token) *oauth2.Token {
	return &oauth2.Token{
		RefreshToken: token.RefreshToken,
		TokenType:    token.TokenType,
		Expiry:       time.Now().Add(-time.Hour),
	}
}

// classifyRefresh decides whether a failed refresh is fatal for the account.
//
// invalid_grant and the AADSTS codes mean the refresh token itself is gone:
// no amount of retrying brings it back, and the only thing that helps is a
// person consenting again. Everything else — a network blip, a 500 from the
// identity provider, this server's own client being refused — is not the
// account's fault, and treating it as fatal would stop a working account over
// a hiccup or a setting.
func (s *tokenSource) classifyRefresh(ctx context.Context, err error) error {
	var retrieve *oauth2.RetrieveError
	if !errors.As(err, &retrieve) {
		return fmt.Errorf("%w: refreshing the access token failed: %w", provider.ErrTemporary, err)
	}
	if clientRejected(retrieve) {
		// This server's registration was refused, not this account's grant:
		// a rotated or expired secret, a deleted app. Every account on the
		// client fails the same way and every one recovers the moment the
		// configuration is fixed, so nothing is written to the account.
		// Temporary, so whatever retries keeps retrying until then.
		if s.ofAnotherClient(retrieve) {
			return fmt.Errorf("%w: %w: %w (%s): authorize the mailbox again",
				provider.ErrTemporary, ErrClientRejected, errAnotherClients, retrieve.ErrorCode)
		}
		s.hear(WebClientRejected)
		return fmt.Errorf("%w: %w (%s%s): check the OAuth client id and secret in the environment",
			provider.ErrTemporary, ErrClientRejected, retrieve.ErrorCode, microsoftDetail(retrieve))
	}

	reason, dead := deadGrantReason(retrieve)
	if !dead {
		return fmt.Errorf("%w: the identity provider refused the refresh: %s",
			provider.ErrTemporary, retrieve.ErrorCode)
	}
	if s.retired.Load() {
		// A grant the account no longer uses died; its current one did not.
		return fmt.Errorf("%w: %s", provider.ErrNeedsReauth, reason)
	}
	// Also detached: the account's state has changed whether or not the
	// request that noticed is still around to hear about it.
	markCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), persistTimeout)
	defer cancel()
	if markErr := s.store.MarkNeedsReauth(markCtx, s.accountID, reason); markErr != nil {
		return fmt.Errorf("%w (and recording it failed: %w)", provider.ErrNeedsReauth, markErr)
	}
	return fmt.Errorf("%w: %s", provider.ErrNeedsReauth, reason)
}

// ofAnotherClient reports whether a refusal of the web client is Google's of
// this one grant, which it answers unauthorized_client once it has taken the
// client's id and secret: one mailbox left from an earlier client must not
// speak for the client, whose wrong secret is invalid_client. Google alone:
// Microsoft answers the same words for an application it does not know, and
// nothing else tells of a mistyped id there.
func (s *tokenSource) ofAnotherClient(err *oauth2.RetrieveError) bool {
	return s.kind == provider.KindGmail && err.ErrorCode == "unauthorized_client"
}

// transientErrorCodes are token-endpoint failures that pass on their own.
// Stopping an account over one would mean a person re-authorising a mailbox
// because the identity provider had a bad minute.
var transientErrorCodes = map[string]bool{
	"temporarily_unavailable": true,
	"server_error":            true,
	"slow_down":               true,
	"authorization_pending":   true,
}

// GrantEnded reports whether reason, an account's state reason, is a grant
// the provider ended as deadGrantReason records one: exactly
// ReasonSignInAgain, or ReasonRefreshTokenInvalid alone or followed by a
// detail in parentheses (" (AADSTS50173: …)"). Any other text, one that
// merely contains those words included, is not.
func GrantEnded(reason string) bool {
	if reason == ReasonSignInAgain || reason == ReasonRefreshTokenInvalid {
		return true
	}
	detail, ok := strings.CutPrefix(reason, ReasonRefreshTokenInvalid+" (")
	return ok && len(detail) > 1 && strings.HasSuffix(detail, ")")
}

// deadGrantReason reports whether a token-endpoint error means the grant is
// gone for good, and says so in words an operator can act on: one of the
// fixed texts GrantEnded recognises, never the provider's own but for
// Microsoft's code.
func deadGrantReason(err *oauth2.RetrieveError) (string, bool) {
	if transientErrorCodes[err.ErrorCode] {
		return "", false
	}
	switch err.ErrorCode {
	case "invalid_grant":
		// Both providers use this for a revoked, expired or password-changed
		// grant. Microsoft adds a code saying which.
		return ReasonRefreshTokenInvalid + microsoftDetail(err), true
	case "interaction_required", "consent_required", "login_required":
		return ReasonSignInAgain, true
	case "unauthorized_client", "invalid_client":
		// The client, not the grant: see clientRejected. Returned here as
		// well so the AADSTS fallback below cannot reclassify it.
		return "", false
	}
	// Microsoft sometimes reports a dead grant without one of the standard
	// error codes, so a recognised AADSTS code in the body still counts —
	// but only when the error code itself was not one of the transient ones
	// handled above.
	if detail := microsoftDetail(err); detail != "" {
		return ReasonRefreshTokenInvalid + detail, true
	}
	return "", false
}

// microsoftDetail extracts the AADSTS code, which is the only part of an Entra
// error worth showing someone.
func microsoftDetail(err *oauth2.RetrieveError) string {
	var body struct {
		ErrorCodes  []int  `json:"error_codes"`
		Description string `json:"error_description"`
		Suberror    string `json:"suberror"`
	}
	if jsonErr := json.Unmarshal(err.Body, &body); jsonErr != nil {
		return ""
	}
	for _, code := range body.ErrorCodes {
		switch code {
		case 70008, 700082:
			return " (AADSTS" + itoa(code) + ": it expired through disuse)"
		case 50173:
			return " (AADSTS50173: the password was changed or the tokens were revoked)"
		case 70000, 700084:
			return " (AADSTS" + itoa(code) + ")"
		}
	}
	if body.Suberror != "" {
		return " (" + body.Suberror + ")"
	}
	// The description carries the code in its text on some responses.
	if idx := strings.Index(body.Description, "AADSTS"); idx >= 0 {
		end := idx + 6
		for end < len(body.Description) && body.Description[end] >= '0' && body.Description[end] <= '9' {
			end++
		}
		return " (" + body.Description[idx:end] + ")"
	}
	return ""
}

func itoa(n int) string { return fmt.Sprintf("%d", n) }
