package imap

import (
	"context"
	"errors"
	"io"
	"net"
	"net/textproto"
	"slices"
	"strings"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"

	"github.com/thehappieco/mailie/internal/provider"
	"github.com/thehappieco/mailie/internal/xoauth2"
)

// classify turns whatever a server or a socket produced into one of the
// provider sentinels.
//
// This is where the two providers' very different ideas of "no" are
// reconciled. Gmail answers a stale token with a SASL continuation carrying
// base64 JSON and only then fails the command; Exchange fails outright with a
// tagged NO; and Exchange has a third answer, "authenticated but not
// connected", which means the credential was fine and the mailbox still would
// not open. Treating any of those as the others produces the two worst
// outcomes available: asking a person to re-consent when their token merely
// expired, or retrying forever against a mailbox that will never answer.
func classify(err error, xo *xoauth2.Client) error {
	if err == nil {
		return nil
	}
	if already := asProviderError(err); already != nil {
		return already
	}

	// A refusal Gmail explained in a continuation. The challenge was recorded
	// while the exchange finished; the command's own error is what arrives
	// here. Its status and scope are the message either way: they are what
	// tells an operator an expired token from one that never reached the
	// mailbox, and they name nobody.
	if xo != nil {
		if ch := xo.Challenge(); ch != nil {
			switch {
			case ch.Expired():
				return wrap(provider.ErrAuthFailed, err, ch.Error())
			case ch.Throttled():
				return wrap(provider.ErrRateLimited, err, ch.Error())
			case ch.ServerFault():
				// The server failing, not refusing. Calling it a dead grant
				// would throw away a consent, or park a working account, over
				// the provider's bad minute.
				return wrap(provider.ErrTemporary, err, ch.Error())
			}
			return wrap(provider.ErrNeedsReauth, err, ch.Error())
		}
	}

	// A socket that timed out or failed — a dial refused, by the server or by
	// the address guard, included — is a closed connection, but not one the
	// server ended: never ErrServerEnded, which is logged as routine.
	if netErr := asNetError(err); netErr != nil {
		if netErr.Timeout() {
			return wrap(provider.ErrConnClosed, err, "the connection timed out")
		}
		return wrap(provider.ErrConnClosed, err, "the connection failed")
	}
	// go-imap fails what is pending with io.ErrUnexpectedEOF when its reader
	// stops with no error of its own: the server hung up, or this side
	// closed the socket, which the session reports itself (closedHere).
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return wrap(provider.ErrServerEnded, err, "the server closed the connection")
	}
	if errors.Is(err, net.ErrClosed) {
		return wrap(provider.ErrConnClosed, err, "the connection was closed on this side")
	}
	if ended := readerStopped(err); ended != nil {
		return ended
	}

	text := err.Error()
	lower := strings.ToLower(text)

	// Ordered from most specific to least: several of these phrases contain
	// the others, and the first match wins.
	switch {
	case containsAny(lower, "authenticated but not connected"):
		// Exchange: the token was accepted and the mailbox still refused.
		// IMAP disabled on the mailbox, a token minted for the wrong resource,
		// too many sessions, or the long-running consumer-account defect.
		return wrap(provider.ErrNotConnected, err,
			"the server authenticated the account but refused to open the mailbox")
	case containsAny(lower, "too many simultaneous connections", "too many connections"):
		// Gmail counts every client the person runs, not only this one.
		return wrap(provider.ErrTooManyConnections, err, "the account has too many open imap connections")
	case containsAny(lower, "authenticationfailed", "authenticate failed", "invalid credentials",
		"invalid_grant", "login failed", "5.7.8", "5.7.3", "535 "):
		return wrap(provider.ErrAuthFailed, err, "the server rejected the credentials")
	case containsAny(lower, "session expired", "* bye", "connection closed", "connection reset"):
		// Gmail ends an OAuth session at roughly the token's lifetime. An
		// ordinary event, not a failure.
		return wrap(provider.ErrServerEnded, err, "the server ended the session")
	case containsAny(lower, "nonexistent", "[trycreate]", "no such mailbox",
		"unknown mailbox", "mailbox doesn't exist", "mailbox does not exist"):
		// [TRYCREATE] is what a server answers when a COPY or MOVE names a
		// folder that is not there — the same condition as [NONEXISTENT] on a
		// SELECT, reached by a different command.
		return wrap(provider.ErrFolderNotFound, err, "the folder does not exist")
	case containsAny(lower, "[limit]", "rate limit", "throttl", "4.7.0", "421 ", "454 "):
		return wrap(provider.ErrRateLimited, err, "the server is throttling this account")
	case containsAny(lower, askedToRetry...):
		return wrap(provider.ErrTemporary, err, "the server asked us to try again later")
	case containsAny(lower, "[toobig]", "message too large", "5.3.4", "552 "):
		return wrap(provider.ErrTooLarge, err, "the message is larger than the server accepts")
	case containsAny(lower, "[clientbug]", "unknown command", "unknown fetch data item", "syntax error"):
		// The server did not understand what we sent, which for this client
		// means a capability it does not have.
		return wrap(provider.ErrUnsupported, err, "the server does not support that command")
	}

	// Anything the decoder could not follow leaves the connection unusable:
	// go-imap fails every pending command and the reader has lost its place.
	// Not the server ending it: a response this client cannot parse ends the
	// connection every time it comes, and must not pass for routine.
	if strings.Contains(lower, "unsupported response") || strings.Contains(lower, "in literal") {
		return wrap(provider.ErrConnClosed, err, "the server sent a response this client cannot parse")
	}
	return wrap(provider.ErrTemporary, err, "the command failed")
}

// readerStopped is what go-imap's reader ended the connection over while it
// read an answer, or nil when err is none of its own. Only its text is left by
// then (it is built with %v), and the text tells apart the two things that
// matter to a caller: an answer that ended early, which the same question may
// well get whole the next time, and one that came whole and cannot be read,
// which it will not (provider.ErrUnreadable).
//
// What is doubtful is an answer that ended early. The caller waits then, where
// for the other it leaves a message out: waiting costs hours, and leaving out
// a message that could be read costs the message. So a literal left open is
// one, which is what the reader says after a body it could not read to its end,
// whatever ended it; and so is a line that is about no message in particular
// and may come beside any (describesNone).
//
// A panic's text goes on with the stack it came from: only its first line is
// read.
func readerStopped(err error) error {
	first, _, _ := strings.Cut(strings.ToLower(err.Error()), "\n")
	answer := strings.HasPrefix(first, "in response") || strings.HasPrefix(first, "imapclient: panic reading response")
	// The line that ends a command, whose own error go-imap does not begin as
	// it does the connection's, and the server's "go ahead" with a command.
	ending := strings.HasPrefix(first, "in resp-") || strings.HasPrefix(first, "in capability-data") ||
		strings.HasPrefix(first, "in continue-req")
	switch {
	case !answer && !ending:
		return nil
	case containsAny(first, "unexpected eof", "connection reset", "broken pipe"):
		return wrap(provider.ErrServerEnded, err, "the server closed the connection in the middle of an answer")
	case containsAny(first, cutShort...):
		return wrap(provider.ErrConnClosed, err, "the connection ended in the middle of an answer")
	case ending:
		return nil
	case describesNone(first):
		return wrap(provider.ErrConnClosed, err, "the server sent a response this client cannot parse")
	}
	return wrap(provider.ErrUnreadable, err, "the server sent an answer this client cannot read")
}

// describesNone reports whether the line go-imap could not read, as its text
// first in small letters says, describes no message, whatever it was: no
// answer at all, as where a failing server, or something in front of it, says
// so in words that are not IMAP's; one that ends a command, this client's or
// none of its own; a status line, a goodbye's included; or a response of a
// type this client does not know. What a message's own description breaks is
// read as data, or found where that should have ended.
func describesNone(first string) bool {
	data, isData := strings.CutPrefix(first, "in response-data: ")
	if isData {
		return containsAny(data, "unsupported response type") ||
			strings.HasPrefix(data, "in resp-") || strings.HasPrefix(data, "in capability-data")
	}
	return strings.HasPrefix(first, "in response") && !strings.Contains(first, "expected crlf")
}

// cutShort is how a socket, or TLS, says that it ended or failed in the middle
// of a read, but for the words readerStopped reads as the server's doing.
var cutShort = []string{
	"timeout", "timed out", "use of closed", "closed pipe", "while a literal is open",
	"read tcp", "write tcp", "tls: ", "network is", "no route to host", "connection abort",
}

// classifyAuth is classify for the authentication step, where a plain refusal
// means the credential and not the connection.
func classifyAuth(err error, xo *xoauth2.Client, shape provider.AuthFailureShape) error {
	if err == nil {
		return nil
	}
	classified := classify(err, xo)

	// Gmail's continuation is the authoritative answer when there is one; the
	// tagged failure that follows says nothing useful.
	if xo != nil && xo.Challenge() != nil {
		return classified
	}
	// Before the shapes below, which would read it as a refused credential: a
	// grant thrown away, or a password counted as refused, over a setting that
	// may be back in an hour.
	if imapOff(err) {
		return wrap(provider.ErrNotConnected, err, "the server says IMAP is turned off for the account")
	}
	if xo == nil && refusesPassword(err, classified) {
		return wrap(provider.ErrAuthFailed, err, "the server rejected the credentials")
	}
	// Exchange says only "NO AUTHENTICATE failed." A token that has simply
	// expired and one that has been revoked look identical here, so the caller
	// refreshes once and only then gives up — which is why this stays
	// ErrAuthFailed rather than escalating to ErrNeedsReauth.
	//
	// Only a refusal nobody recognised, though. A server that said to come
	// back later meant it: read as a refusal, two of those in a row become a
	// dead grant, and a consent is thrown away or a working account parked
	// because Exchange had a bad minute.
	if shape == provider.AuthFailureTagged && errors.Is(classified, provider.ErrTemporary) &&
		!containsAny(strings.ToLower(err.Error()), askedToRetry...) {
		return wrap(provider.ErrAuthFailed, err, "the server rejected the credentials")
	}
	return classified
}

// refusesPassword reports whether what a server answered a LOGIN refuses the
// name or the password it was sent. A tagged NO does, whatever else its words
// would mean of another command ("mailbox does not exist", "session expired"),
// unless it says something this package knows that is no refusal: too many
// connections, throttling, a failure that will pass. "Try again" alone is none
// where the reply names what was wrong: "login incorrect, please try again"
// asks for another password, and whoever counts the wrong ones would count
// none of them.
func refusesPassword(err, classified error) bool {
	var status *imap.Error
	if !errors.As(err, &status) || status.Type != imap.StatusResponseTypeNo {
		return false
	}
	for _, other := range []error{provider.ErrNotConnected, provider.ErrTooManyConnections, provider.ErrRateLimited} {
		if errors.Is(classified, other) {
			return false
		}
	}
	lower := strings.ToLower(status.Error())
	if !containsAny(lower, askedToRetry...) {
		return true
	}
	return !containsAny(lower, willPass...) &&
		(containsAny(lower, namesTheCredential...) || containsAny(lower, "incorrect", "invalid", "wrong"))
}

// unanswered is what a connection failed with before its server said anything
// a login is judged by: in the place of its greeting, or once a login was sent
// and before its tagged answer. Whatever words came with it refuse nothing, so
// it is always a connection that closed, and one the server ended when it said
// goodbye or hung up.
func unanswered(err error) error {
	classified := classify(err, nil)
	switch {
	case errors.Is(classified, provider.ErrConnClosed):
	case statusOf(err) != nil:
		classified = wrap(provider.ErrServerEnded, err, "the server refused the connection")
	default:
		classified = wrap(provider.ErrConnClosed, err, "the server did not answer as an imap server does")
	}
	return withoutReply(classified)
}

// askedToRetry is how servers say a failure will pass: Gmail's and Dovecot's
// response codes, and the words Exchange uses when a backend is down
// ("Server Unavailable. 15").
var askedToRetry = append([]string{"try again"}, willPass...)

// willPass is askedToRetry without the words that may ask for something else
// than time.
var willPass = []string{"[unavailable]", "[inuse]", "temporarily", "server unavailable"}

// imapOff reports whether a server refused a sign-in because IMAP is turned
// off for the account, or for its whole domain, which it says in words and no
// code of its own. Only a tagged NO, and only these sentences, as Gmail and a
// few others write them; one that also says to come back later is believed
// there. One that names the credential too ("invalid credentials or IMAP is
// disabled", which is how some servers answer a wrong password) is a refused
// credential, the likelier of the two. Read in the authentication step alone:
// anywhere else the same words could be a folder's name.
func imapOff(err error) bool {
	var status *imap.Error
	if !errors.As(err, &status) || status.Type != imap.StatusResponseTypeNo {
		return false
	}
	lower := strings.ToLower(status.Error())
	return containsAny(lower, saysIMAPIsOff...) && !containsAny(lower, askedToRetry...) &&
		!containsAny(lower, namesTheCredential...)
}

var saysIMAPIsOff = []string{
	"not enabled for imap", "yet to enable imap",
	"imap is not enabled", "imap access is not enabled",
	"imap is disabled", "imap access is disabled",
}

// namesTheCredential is a refusal's words for the credential itself. The
// response code alone, [AUTHENTICATIONFAILED], is none of them: a server
// sends it with a sentence that is only about IMAP too.
var namesTheCredential = []string{"credential", "password", "authentication failed"}

func containsAny(haystack string, needles ...string) bool {
	for _, n := range needles {
		if strings.Contains(haystack, n) {
			return true
		}
	}
	return false
}

// wrap attaches a sentinel to a cause without letting the server's own text
// reach a caller: banners and NO lines carry addresses, and occasionally a
// token.
func wrap(sentinel, cause error, message string) error {
	return &classifiedError{sentinel: sentinel, cause: cause, message: message}
}

type classifiedError struct {
	sentinel error
	cause    error
	message  string
}

func (e *classifiedError) Error() string { return e.message }

// Unwrap reports both the sentinel and the cause, so errors.Is finds the
// classification and a log can still say what the server said.
func (e *classifiedError) Unwrap() []error { return []error{e.sentinel, e.cause} }

// ServerReply is the server's own status line when the cause is one — a
// tagged NO or BAD, response code and text — for provider.ServerReply.
// Nothing else: a decoder's error can quote the mail it choked on. A line
// without text, as withoutReply leaves one, is its status and code alone.
func (e *classifiedError) ServerReply() string {
	var status *imap.Error
	if !errors.As(e.cause, &status) {
		return ""
	}
	if status.Text != "" {
		return status.Error()
	}
	line := "imap: " + string(status.Type)
	if status.Code != "" {
		line += " [" + string(status.Code) + "]"
	}
	return line
}

// withoutReply is a classified error without a word of what the server wrote,
// for a connection that was sent a password. A server may repeat the command
// it refuses, and a LOGIN command carries the password: nothing the server
// wrote may stay in the error, where a log line, or anything that opens it,
// would find it. What is left is what the server cannot write freely — the
// status and a response code of the known list, or the reply code of an SMTP
// server — and what this side made: the failures of a connection, a
// certificate that does not verify, a refusal of this package's own. Any other
// cause is dropped whole: a decoder's error quotes the line it choked on. The
// classification and its message are this package's own, and stay.
func withoutReply(err error) error {
	if err == nil {
		return nil
	}
	var classified *classifiedError
	if errors.As(err, &classified) {
		return &classifiedError{
			sentinel: classified.sentinel, cause: withoutReply(classified.cause), message: classified.message,
		}
	}
	var status *imap.Error
	if errors.As(err, &status) {
		return &imap.Error{Type: status.Type, Code: knownCode(status.Code)}
	}
	if reply := replyOf(err); reply != nil {
		return &textproto.Error{Code: reply.Code, Msg: enhancedCode(reply)}
	}
	if asProviderError(err) != nil {
		return err
	}
	if cause := unverified(err); cause != nil {
		return cause
	}
	for _, own := range []error{
		context.Canceled, context.DeadlineExceeded, io.EOF, io.ErrUnexpectedEOF, net.ErrClosed,
	} {
		if errors.Is(err, own) {
			return own
		}
	}
	if netErr := asNetError(err); netErr != nil {
		return netErr
	}
	return errReplyLeftOut
}

// errReplyLeftOut stands for a cause withoutReply dropped.
var errReplyLeftOut = errors.New("imap: the cause is left out, since a server's words may repeat the password")

// knownCode is a response code this client knows, or none: a server may write
// anything where a code goes.
func knownCode(code imap.ResponseCode) imap.ResponseCode {
	upper := imap.ResponseCode(strings.ToUpper(string(code)))
	if slices.Contains(knownCodes, upper) {
		return upper
	}
	return ""
}

// knownCodes are the response codes of RFC 3501, 4469, 5530 and 9051 a server
// may refuse a command of this client's with.
var knownCodes = []imap.ResponseCode{
	imap.ResponseCodeAlert, imap.ResponseCodeAlreadyExists, imap.ResponseCodeAuthenticationFailed,
	imap.ResponseCodeAuthorizationFailed, imap.ResponseCodeBadCharset, imap.ResponseCodeCannot,
	imap.ResponseCodeClientBug, imap.ResponseCodeContactAdmin, imap.ResponseCodeCorruption,
	imap.ResponseCodeExpired, imap.ResponseCodeHasChildren, imap.ResponseCodeInUse, imap.ResponseCodeLimit,
	imap.ResponseCodeNonExistent, imap.ResponseCodeNoPerm, imap.ResponseCodeOverQuota, imap.ResponseCodeParse,
	imap.ResponseCodePrivacyRequired, "READ-ONLY", imap.ResponseCodeServerBug, imap.ResponseCodeTooBig,
	imap.ResponseCodeTryCreate, imap.ResponseCodeUnavailable,
}

// statusOf is the server's status line in err, as a cause for wrap, or nil.
func statusOf(err error) error {
	var status *imap.Error
	if errors.As(err, &status) {
		return status
	}
	return nil
}

func asProviderError(err error) error {
	for _, sentinel := range []error{
		provider.ErrNeedsReauth, provider.ErrAuthFailed, provider.ErrNotConnected,
		provider.ErrTooManyConnections, provider.ErrConnClosed, provider.ErrRateLimited,
		provider.ErrFolderNotFound, provider.ErrUIDValidityChanged, provider.ErrMessageGone,
		provider.ErrUnsupported, provider.ErrTooLarge, provider.ErrTerminal,
		provider.ErrOutcomeUnknown, provider.ErrTemporary,
	} {
		if errors.Is(err, sentinel) {
			return err
		}
	}
	return nil
}

func asNetError(err error) net.Error {
	var netErr net.Error
	if errors.As(err, &netErr) {
		return netErr
	}
	return nil
}

// isClosed reports whether a client is past the point of being useful.
func isClosed(c *imapclient.Client) bool {
	select {
	case <-c.Closed():
		return true
	default:
		return false
	}
}
