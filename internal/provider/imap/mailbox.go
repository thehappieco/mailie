package imap

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"strings"
	"sync/atomic"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	"github.com/emersion/go-message/charset"

	"github.com/thehappieco/mailie/internal/provider"
	"github.com/thehappieco/mailie/internal/xoauth2"
)

const dialTimeout = 20 * time.Second

// Mailbox is one account's connection factory.
type Mailbox struct {
	cfg     provider.Config
	profile provider.Profile
	// sender is the account's one submitter: its lock is what serialises
	// the account's sends.
	sender *Sender
}

var _ provider.Mailbox = (*Mailbox)(nil)

// New builds a mailbox for an account.
func New(cfg provider.Config) (*Mailbox, error) {
	if cfg.IMAPAddr == "" {
		return nil, errors.New("imap: no server address")
	}
	if cfg.Credentials.User == "" {
		return nil, errors.New("imap: no login user")
	}
	if cfg.Credentials.Password == "" && cfg.Credentials.Tokens == nil {
		return nil, errors.New("imap: neither a password nor a token source")
	}
	profile := provider.ProfileFor(cfg.Kind)
	return &Mailbox{cfg: cfg, profile: profile, sender: &Sender{cfg: cfg, profile: profile}}, nil
}

func (m *Mailbox) Kind() provider.Kind       { return m.cfg.Kind }
func (m *Mailbox) Profile() provider.Profile { return m.profile }
func (m *Mailbox) Close() error              { return nil }

// Open dials and authenticates one connection.
//
// The retry is the interesting part. A server that refuses a bearer token
// usually means the token expired, not that the grant is gone — and the two
// are indistinguishable from the outside on Exchange, which says only
// "AUTHENTICATE failed". So the first refusal invalidates the cached access
// token, takes a fresh one and tries once more. Only if that also fails, or
// if the refresh itself came back with invalid_grant, does the account stop
// and ask for consent. Getting this backwards means telling people to
// re-authorise their mailbox every time a token ages out.
func (m *Mailbox) Open(ctx context.Context, role provider.Role) (provider.Session, error) {
	sess, err := m.open(ctx, role, false)
	if err == nil {
		return sess, nil
	}
	if !errors.Is(err, provider.ErrAuthFailed) || !m.cfg.Credentials.UsesOAuth() {
		return nil, err
	}

	retried, retryErr := m.open(ctx, role, true)
	if retryErr == nil {
		return retried, nil
	}
	// A second refusal with a token minted seconds ago is a grant that is
	// really gone. What the server said the second time goes along, for the
	// log — its words and its status line, but not its sentinel, so nothing
	// downstream can read this as the retryable ErrAuthFailed it grew out of.
	if errors.Is(retryErr, provider.ErrAuthFailed) {
		return nil, wrap(provider.ErrNeedsReauth, statusOf(retryErr),
			provider.ErrNeedsReauth.Error()+": the server rejected a freshly refreshed access token: "+retryErr.Error())
	}
	return nil, retryErr
}

func (m *Mailbox) open(ctx context.Context, role provider.Role, forceRefresh bool) (provider.Session, error) {
	events := make(chan provider.IdleEvent, idleEventBuffer)
	sess := &session{
		role:     role,
		profile:  m.profile,
		spool:    m.cfg.SpoolDir,
		password: !m.cfg.Credentials.UsesOAuth(),
		events:   events,
		log:      m.cfg.Log,
	}

	options := &imapclient.Options{
		// Without this, a subject encoded in anything but UTF-8 arrives as
		// mojibake and stays that way in the index.
		WordDecoder: &mime.WordDecoder{CharsetReader: charset.Reader},
	}
	if role == provider.RoleIdle {
		options.UnilateralDataHandler = sess.unilateralHandler()
	}

	conn, err := m.dial(ctx)
	if err != nil {
		return nil, classify(err, nil)
	}
	if m.cfg.DebugWriter != nil {
		sess.trace = &trace{to: m.cfg.DebugWriter}
		conn = traced{Conn: conn, trace: sess.trace}
	}
	sess.connect(conn, options)

	// Nobody else holds this connection yet, so a caller that gives up has
	// it closed at once instead of waiting for the server's answer, which
	// run would do for a connection other callers share. It is also what
	// ends the CAPABILITY go-imap sends on its own.
	stop := context.AfterFunc(ctx, func() {
		defer sess.recovered("closing a connection nobody waits for")
		sess.hangUp()
	})
	err = m.authenticate(ctx, sess, forceRefresh)
	if err == nil {
		err = m.negotiate(ctx, sess)
	}
	if !stop() && err == nil {
		err = wrap(provider.ErrConnClosed, ctx.Err(), "the request was cancelled")
	}
	if err != nil {
		// Never reuse a connection that failed to open: it may be sitting
		// mid-exchange, and the next command would be read as a SASL
		// response.
		sess.hangUp()
		return nil, err
	}
	return sess, nil
}

// negotiate asks the server what it can do, once signed in, and enables the
// one thing this client enables. Bounded as the login is: a server that takes
// the login and then says nothing would otherwise hold the caller, and the
// account's connection with it, for as long as the socket stayed open.
func (m *Mailbox) negotiate(ctx context.Context, sess *session) error {
	var caps imap.CapSet
	err := sess.run(ctx, opTimeout, func() (err error) {
		caps, err = sess.capabilities()
		return err
	})
	if err != nil {
		return sess.classify(err)
	}
	sess.caps = capsFrom(caps)
	sess.utf8Names = caps.Has(imap.CapIMAP4rev2)

	// UTF8=ACCEPT, and only that, when the server offers it.
	//
	// Not a nicety. go-imap decides to send mailbox names as raw UTF-8 the
	// moment a server *advertises* IMAP4rev2 — but a server that advertises
	// it keeps decoding names as modified UTF-7 until the client enables
	// something. Skip this and every folder whose name carries an accent
	// becomes unreachable, which is most of them: both providers localise
	// their default folder names, and people name their own folders in their
	// own language.
	//
	// UTF8=ACCEPT rather than IMAP4rev2, deliberately. Enabling IMAP4rev2
	// makes the server report expunges as VANISHED, a response this client's
	// decoder does not understand: it ends the connection and fails every
	// pending command, so a single MOVE would break the account. UTF8=ACCEPT
	// fixes the names and leaves expunge reporting alone.
	//
	// Nothing else is ever enabled. QRESYNC is the other route to VANISHED.
	if !caps.Has(imap.CapUTF8Accept) {
		return nil
	}
	var enabled *imapclient.EnableData
	err = sess.run(ctx, opTimeout, func() (err error) {
		enabled, err = sess.client.Enable(imap.CapUTF8Accept).Wait()
		return err
	})
	if err != nil {
		return sess.classify(err)
	}
	sess.utf8Names = sess.utf8Names || enabled.Caps.Has(imap.CapUTF8Accept)
	return nil
}

// capabilities asks the server what it can do. Asked every time, never read
// from what go-imap keeps (Client.Caps): for a moment after the login that is
// still the greeting's list, and most servers offer more once signed in, so a
// connection would now and then go without MOVE or IDLE for its whole life. A
// server that refuses to say is one with no extensions.
func (s *session) capabilities() (imap.CapSet, error) {
	caps, err := s.client.Capability().Wait()
	var refused *imap.Error
	if errors.As(err, &refused) {
		return imap.CapSet{}, nil
	}
	return caps, err
}

func (m *Mailbox) tlsConfig() *tls.Config {
	if m.cfg.TLSConfig != nil {
		return m.cfg.TLSConfig
	}
	host, _, err := net.SplitHostPort(m.cfg.IMAPAddr)
	if err != nil {
		host = m.cfg.IMAPAddr
	}
	return &tls.Config{ServerName: host, MinVersion: tls.VersionTLS12}
}

// dial connects, and stops with ctx: the resolution, the connection and the
// TLS handshake alike, on no goroutine of its own. The library dials the same
// way, but takes no context.
func (m *Mailbox) dial(ctx context.Context) (net.Conn, error) {
	// Control runs on the resolved address, so a host that passed the check
	// when the account was added and resolves somewhere private now is still
	// refused.
	dialer := &net.Dialer{Timeout: dialTimeout, Control: m.cfg.DialControl}
	dial := dialer.DialContext
	// Tests only: the in-process server speaks plain TCP.
	if !m.cfg.AllowInsecureAuth {
		config := m.tlsConfig().Clone()
		if config.NextProtos == nil {
			config.NextProtos = []string{"imap"}
		}
		dial = (&tls.Dialer{NetDialer: dialer, Config: config}).DialContext
	}
	conn, err := dial(ctx, "tcp", m.cfg.IMAPAddr)
	if err != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return conn, err
}

func (m *Mailbox) authenticate(ctx context.Context, sess *session, forceRefresh bool) error {
	creds := m.cfg.Credentials

	if !creds.UsesOAuth() {
		// The server speaks first, as IMAP has it, and go-imap would send the
		// login without waiting for it: to a port that speaks something else,
		// which would answer a password, or to a server that is hanging up.
		if err := sess.run(ctx, opTimeout, sess.client.WaitGreeting); err != nil {
			return unanswered(err)
		}
		// Its answer may repeat it, so the trace hears nothing until the
		// login was taken, and never when it was not.
		sess.trace.mute(true)
		// Set by the login itself: a caller that left before it, or a
		// connection already closed, sends nothing and leaves it unset.
		var sent atomic.Bool
		err := sess.run(ctx, opTimeout, func() error {
			sent.Store(true)
			return sess.client.Login(creds.User, creds.Password).Wait()
		})
		if err != nil {
			if sent.Load() && statusOf(err) == nil {
				// No status line of the server's: go-imap answers a
				// command with an *imap.Error for a tagged NO or BAD, and
				// for nothing else.
				failed := unanswered(err)
				return wrap(provider.ErrLoginUnanswered, failed, failed.Error())
			}
			return withoutReply(classifyAuth(err, nil, m.profile.AuthFailureShape))
		}
		sess.trace.mute(false)
		return nil
	}

	if forceRefresh {
		creds.Tokens.Invalidate()
	}
	token, err := creds.Tokens.Token(ctx)
	if err != nil {
		// The token source classifies its own failures: invalid_grant and the
		// AADSTS codes arrive here already meaning "needs re-authorisation".
		return err
	}

	xo := xoauth2.NewClient(creds.User, token)
	authErr := sess.run(ctx, opTimeout, func() error { return sess.client.Authenticate(xo) })
	// The provider's own servers keep their words, unlike a password's: they
	// were sent a token that lasts an hour, and what they say is what tells
	// one refusal from another.
	return classifyAuth(authErr, xo, m.profile.AuthFailureShape)
}

// trace is the raw protocol of one connection on its way to the log
// (Config.DebugWriter), without the login that carries a password.
type trace struct {
	to    io.Writer
	muted atomic.Bool
}

// mute stops the trace, saying so, or starts it again. A connection that is
// not traced has none.
func (t *trace) mute(on bool) {
	if t == nil {
		return
	}
	if on {
		//nolint:errcheck // a trace that cannot be written fails no login
		_, _ = io.WriteString(t.to, "[a login with a password, left out of this trace]\r\n")
	}
	t.muted.Store(on)
}

func (t *trace) write(p []byte) {
	if !t.muted.Load() {
		//nolint:errcheck // a trace that cannot be written fails nothing
		_, _ = t.to.Write(p)
	}
}

// traced is a connection whose trace gets every byte of it, both ways, before
// anything here has read it: what a wire refuses is what a trace is for.
type traced struct {
	net.Conn
	trace *trace
}

func (t traced) Read(p []byte) (int, error) {
	n, err := t.Conn.Read(p)
	t.trace.write(p[:n])
	return n, err
}

func (t traced) Write(p []byte) (int, error) {
	n, err := t.Conn.Write(p)
	t.trace.write(p[:n])
	return n, err
}

// unilateralHandler feeds the idle session's event channel.
//
// Every one of these runs on the client's read goroutine, and go-imap says so:
// the handler blocks the client while it runs. Issuing a command from here
// deadlocks the connection, and doing real work here stalls every response the
// connection is waiting for. So they push a signal and return — and when the
// channel is full they drop it and set a flag, because every signal means the
// same thing and the answer to losing one is the pass the flag will trigger.
func (s *session) unilateralHandler() *imapclient.UnilateralDataHandler {
	return &imapclient.UnilateralDataHandler{
		Expunge: func(seqNum uint32) {
			// The sequence number is deliberately not translated to a UID:
			// doing so would mean trusting a local shadow of the mailbox's
			// ordering. It only means "run the UID diff".
			s.push(provider.IdleEvent{Kind: provider.IdleExpunge, SeqNum: seqNum, At: time.Now()})
		},
		Mailbox: func(data *imapclient.UnilateralDataMailbox) {
			if data.NumMessages == nil {
				return
			}
			s.push(provider.IdleEvent{
				Kind: provider.IdleExists, NumMessages: *data.NumMessages, At: time.Now(),
			})
		},
		Fetch: func(msg *imapclient.FetchMessageData) {
			// This one is invoked in its own goroutine, unlike the two above,
			// and it carries a stream that must be read before the client can
			// move on. That it came is all anybody wants of it, so nothing of
			// it is kept. It may still run once the session is closed.
			defer s.recovered("reading what an idle connection heard")
			for msg.Next() != nil {
				continue
			}
			s.push(provider.IdleEvent{Kind: provider.IdleFetch, SeqNum: msg.SeqNum, At: time.Now()})
		},
	}
}

func (s *session) push(ev provider.IdleEvent) {
	s.eventsMu.Lock()
	defer s.eventsMu.Unlock()
	if s.eventsOver {
		return
	}
	select {
	case s.events <- ev:
	default:
		s.overflow.Store(true)
	}
}

// capsFrom reads the capabilities the sync engine branches on.
//
// Read after authentication, because Gmail advertises almost all of these only
// once logged in, and checked rather than assumed per provider: an account on
// an unexpected server should degrade to the slower path, not fail.
func capsFrom(set imap.CapSet) provider.Caps {
	out := provider.Caps{
		CondStore:  set.Has(imap.CapCondStore),
		ESearch:    set.Has(imap.CapESearch),
		Move:       set.Has(imap.CapMove),
		UIDPlus:    set.Has(imap.CapUIDPlus),
		SpecialUse: set.Has(imap.CapSpecialUse),
		ListStatus: set.Has(imap.CapListStatus),
		Idle:       set.Has(imap.CapIdle),
		UTF8Accept: set.Has(imap.CapUTF8Accept),
	}
	for cap := range set {
		name := string(cap)
		out.Raw = append(out.Raw, name)
		if limit, ok := strings.CutPrefix(name, "APPENDLIMIT="); ok {
			var n int64
			if _, err := fmt.Sscanf(limit, "%d", &n); err == nil {
				out.AppendLimit = n
			}
		}
	}
	return out
}
