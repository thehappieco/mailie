// Package imap drives go-imap and go-mail on behalf of the rest of the server.
//
// It is the only package allowed to import either — the linter enforces it —
// because both have edges that are easy to get wrong in ways nothing catches
// until mail goes missing:
//
//   - In go-imap, whether a command addresses UIDs or sequence numbers is
//     decided by the dynamic type of the number set. Passing the wrong one
//     silently operates on different messages.
//   - Unilateral data handlers run on the client's read goroutine. Issuing a
//     command from one deadlocks the connection.
//   - There are no timeout knobs. A hung server is a hung account until
//     something closes the socket.
//   - Any response the decoder does not recognise ends the connection and
//     fails every pending command — which is why this package never enables
//     QRESYNC and never asks for Gmail's X-GM items.
//
// Everything above is contained here, behind provider.Session.
package imap

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"

	"github.com/thehappieco/mailie/internal/obs"
	"github.com/thehappieco/mailie/internal/provider"
)

// Operation deadlines. go-imap exposes none of its own: how long the server may
// be silent in the middle of an answer is the wire's (wire.go), and the only way
// to bound an operation is a timer that closes the client, which is what these
// drive.
const (
	opTimeout    = 60 * time.Second
	fetchTimeout = 10 * time.Minute
	noopTimeout  = 30 * time.Second
	// idleEventBuffer is how many unilateral signals can queue before they
	// start being dropped. Dropping is safe — every signal means the same
	// thing, "look again" — but the consumer must learn it happened.
	idleEventBuffer = 64
	// abandonAfter is how long go-imap has to come back once its connection has
	// closed, before it is left behind (do).
	abandonAfter = 2 * time.Second
	// maxFolderName is the longest name of a folder that is kept, in bytes: no
	// server lets a person write one of half that.
	maxFolderName = 1 << 10
	// maxHeader is the longest header block that is read whole: Dovecot, which
	// says every word of the longest there may be, has one of ten megabytes.
	maxHeader = 16 << 20
	// maxFlagsKept is about the most memory the flags of one answer take where
	// it is held whole, which is for the few messages an action names: each of a
	// hundred with a hundred flags of its own.
	maxFlagsKept = 4 << 20
)

// session is one authenticated connection.
type session struct {
	client  *imapclient.Client
	wire    *wire
	caps    provider.Caps
	role    provider.Role
	profile provider.Profile
	spool   string
	// whose is the workspace the mailbox is in, that what this connection holds
	// is counted with (held).
	whose string
	// password is a connection signed in with a password, whose errors keep
	// no word of the server's (classify).
	password bool
	// utf8Names is a connection whose commands name a folder as it is, and not
	// in modified UTF-7 (canName).
	utf8Names bool

	mu       sync.Mutex
	selected *provider.FolderStatus
	// selectedReadOnly tracks how the folder was opened. A STORE against a
	// mailbox opened with EXAMINE is refused, so a write re-selects first.
	selectedReadOnly bool

	events   chan provider.IdleEvent
	overflow atomic.Bool
	// eventsOver is the channel closed. What feeds it runs on goroutines of
	// the client's, which a session that closes does not wait for (push).
	eventsMu   sync.Mutex
	eventsOver bool

	// log is where the connection says what nobody it returns to would, nil
	// for the default logger (logger).
	log *slog.Logger

	// trace is this connection's raw protocol trace, nil when it has none.
	trace *trace

	closeOnce sync.Once
	// closedBy is why this side closed the connection, once it has
	// (closedHere).
	closedMu sync.Mutex
	closedBy error
}

var _ provider.Session = (*session)(nil)

func (s *session) Caps() provider.Caps { return s.caps }
func (s *session) Role() provider.Role { return s.role }

func (s *session) Selected() *provider.FolderStatus {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.selected == nil {
		return nil
	}
	out := *s.selected
	return &out
}

func (s *session) Events() <-chan provider.IdleEvent { return s.events }

func (s *session) Overflowed() bool { return s.overflow.Swap(false) }

// run bounds one command.
//
// The timer closes the client rather than cancelling anything, because there
// is nothing to cancel: a command in flight owns the connection until the
// server answers. Closing is what turns a hung server into an error the caller
// can classify.
//
// A caller that gives up is not a hung server. A context already done sends
// nothing and leaves the connection as it was. One that ends while the
// command runs cannot stop it — go-imap takes no context — so the command
// runs to its tagged response, and a command that completed has had its
// response read to the end: the connection is in step and stays open. That
// matters because the interactive connection is shared, and a person moving
// down a message list cancels a read on every click; closing it each time
// would cost a login per message and count against the provider's limits.
// Only a command that failed after its caller left is taken to have left the
// connection in a state nobody checked, and closed.
func (s *session) run(ctx context.Context, timeout time.Duration, fn func() error) error {
	return s.runCommand(ctx, timeout, false, fn)
}

// runWrite is run for a command that changes the mailbox: STORE, MOVE, COPY,
// UID EXPUNGE. Once one is on the wire the server carries it out whether or
// not anybody still waits, so a caller that left while it ran gets what the
// server answered — the UIDs a MOVE reported, the flags a STORE set — not
// "cancelled": reporting a change that was made as one that was not leaves
// the caller's record of the mailbox wrong, and what the server said is gone
// with the response. A caller already gone before it is sent still sends
// nothing, and the timer still bounds a server that does not answer.
func (s *session) runWrite(ctx context.Context, timeout time.Duration, fn func() error) error {
	return s.runCommand(ctx, timeout, true, fn)
}

func (s *session) runCommand(ctx context.Context, timeout time.Duration, write bool, fn func() error) error {
	if err := ctx.Err(); err != nil {
		return wrap(provider.ErrConnClosed, err, "the request was cancelled before it was sent")
	}
	if cause := s.CloseCause(); cause != nil {
		// Nothing can be sent: what the caller learns is why.
		return cause
	}
	untilDeadline := false
	if deadline, ok := ctx.Deadline(); ok {
		if remaining := time.Until(deadline); remaining < timeout {
			timeout, untilDeadline = remaining, true
		}
	}
	if timeout <= 0 {
		return wrap(provider.ErrConnClosed, ctx.Err(), "the request deadline had already passed")
	}

	done := make(chan struct{})
	var timedOut atomic.Bool
	timer := time.AfterFunc(timeout, func() {
		defer s.recovered("closing a connection that did not answer")
		select {
		case <-done:
		default:
			// Closing is the only way to interrupt a command in flight:
			// go-imap exposes no deadline, and the connection owns the
			// socket until the server answers.
			timedOut.Store(true)
			s.closedHere(errNoAnswer)
			s.hangUp()
		}
	})
	defer func() {
		timer.Stop()
		close(done)
	}()

	err := s.do(fn)
	if untilDeadline && timedOut.Load() {
		// The timer and the context end at the same moment, the context at
		// times a hair later: what ended the command is the context, and it
		// is reported as such every time.
		<-ctx.Done()
	}
	ctxErr := ctx.Err()
	if ctxErr == nil {
		if err != nil && timedOut.Load() {
			// What the command got is the close, which go-imap reports as
			// it does the server hanging up.
			return wrap(provider.ErrConnClosed, err, errNoAnswer.Error())
		}
		return err
	}
	// The caller left while the command ran. Unless the timer fired — it
	// has closed the connection, and the command never got its answer — the
	// server answered it.
	answered := err == nil || timer.Stop()
	if err != nil {
		// Failed with nobody waiting for it: whatever it left on the
		// connection is not worth a later caller finding out. A timer that
		// fired has closed it already.
		s.closedHere(wrap(provider.ErrConnClosed, ctxErr, "the request was cancelled"))
		s.hangUp()
	}
	if write && answered {
		// A change the server made, or refused, is what the caller learns.
		return err
	}
	// A command that completed leaves the connection as usable as any
	// other; the caller still learns it was cancelled.
	return wrap(provider.ErrConnClosed, ctxErr, "the request was cancelled")
}

// do runs fn, which waits for go-imap, and always comes back: with what fn
// returned, or without it a moment after the connection closed. Closing it fails
// every command go-imap has pending, but go-imap also waits with no way to be
// woken: for a server to say "go ahead" with the next part of a command that
// same server has already refused, or, in its reader, for somebody to take what
// it read. fn, and with it one goroutine and a closed client, is then lost for
// as long as the daemon runs, and nothing else is. What fn sets is read only
// when it returned.
func (s *session) do(fn func() error) error {
	done := make(chan error, 1)
	go func() {
		defer func() {
			if p := recover(); p != nil {
				done <- s.panicked("running a command", p)
			}
		}()
		done <- fn()
	}()
	select {
	case err := <-done:
		return err
	case <-s.wire.closed:
	}
	// What was pending is failing by now, with the server's answer when there
	// was one.
	select {
	case err := <-done:
		return err
	case <-time.After(abandonAfter):
		return io.ErrUnexpectedEOF
	}
}

// connect gives the session its connection, with a wire between it and go-imap.
func (s *session) connect(conn net.Conn, options *imapclient.Options) {
	s.wire = newWire(conn, s.whose, s.refused)
	s.client = imapclient.New(s.wire, options)
}

// hangUp closes the connection, which ends whatever go-imap has under way on
// it, and waits for none of that.
func (s *session) hangUp() {
	//nolint:errcheck // what ended the connection is what gets reported
	_ = s.wire.Close()
}

// refused hears what the wire ended the connection for. It is said here, once:
// to everybody else it is one more connection that closed. But for an answer
// about messages, which whoever asked for them hears, and asks for fewer.
func (s *session) refused(cause error) {
	s.closedHere(cause)
	if !errors.Is(cause, provider.ErrUnreadable) {
		s.logger().Warn("a mail server's answer was refused, and its connection ended", "why", cause.Error())
	}
}

// classify is classify for what a command of this connection failed with. A
// server that lost its place may still answer a later command by repeating the
// login, so on a connection signed in with a password no command's error keeps
// its words (withoutReply). What the wire refused is what failed every command
// after it, whatever go-imap made of that.
func (s *session) classify(err error) error {
	if own := s.endedBy(); errors.Is(own, errRefused) && asProviderError(err) == nil && statusOf(err) == nil {
		return own
	}
	classified := classify(err, nil)
	if s.password {
		return withoutReply(classified)
	}
	return classified
}

func (s *session) ListFolders(ctx context.Context, withStatus bool) ([]provider.Folder, error) {
	var options imap.ListOptions
	// Never SelectSpecialUse: Exchange Online rejects the LIST-EXTENDED
	// selector outright, and servers that have SPECIAL-USE send the
	// attributes without being asked.
	if withStatus && s.caps.ListStatus {
		options.ReturnStatus = &imap.StatusOptions{
			NumMessages: true, NumUnseen: true, UIDNext: true, UIDValidity: true,
			HighestModSeq: s.caps.CondStore,
		}
		// Once the LIST carries a RETURN option it is an extended LIST, and
		// Dovecot then sends the SPECIAL-USE attributes only when they are
		// asked for too: without this, every role would silently fall back
		// to the name table. A return option, not the selector Exchange
		// rejects — and Exchange advertises neither extension anyway.
		options.ReturnSpecialUse = s.caps.SpecialUse
	}

	var data []*imap.ListData
	unnamed := 0
	err := s.run(ctx, opTimeout, func() error {
		cmd := s.client.List("", "*", &options)
		for d := cmd.Next(); d != nil; d = cmd.Next() {
			if s.canName(d.Mailbox) {
				data = append(data, d)
			} else {
				unnamed++
			}
		}
		return cmd.Close()
	})
	if err != nil {
		return nil, s.classify(err)
	}
	if unnamed += s.wire.leftOut(); unnamed > 0 {
		s.logger().Warn("folders whose names no command can hold, or nobody can read, were left out", "folders", unnamed)
	}

	out := make([]provider.Folder, 0, len(data))
	for _, d := range data {
		f := provider.Folder{
			// Stored exactly as it arrived: go-imap has already decoded
			// modified UTF-7 and will re-encode it for SELECT.
			Name:       d.Mailbox,
			Delim:      d.Delim,
			Attrs:      d.Attrs,
			Selectable: true,
		}
		for _, attr := range d.Attrs {
			if attr == imap.MailboxAttrNoSelect || attr == imap.MailboxAttrNonExistent {
				f.Selectable = false
			}
		}
		if d.Status != nil {
			f.Status = statusFromData(d.Status)
		}
		out = append(out, f)
	}
	return out, nil
}

// canName reports whether a folder can be named to its server. In modified UTF-7
// a name may have any character there is. One that goes as it is goes in quotes,
// which hold any but NUL and the two that end a line. A name with what Unicode
// has for control in it is an ordinary folder's: it is what is left of one that
// somebody's program encoded twice.
func (s *session) canName(folder string) bool {
	return folder != "" && len(folder) <= maxFolderName &&
		(!s.utf8Names || !strings.ContainsAny(folder, "\x00\r\n"))
}

func (s *session) Select(ctx context.Context, name string, readOnly bool, expectUIDValidity uint32) (provider.FolderStatus, error) {
	options := &imap.SelectOptions{ReadOnly: readOnly, CondStore: s.caps.CondStore}

	var data *imap.SelectData
	err := s.run(ctx, opTimeout, func() error {
		var err error
		data, err = s.client.Select(name, options).Wait()
		return err
	})
	if err != nil {
		// A SELECT that fails leaves no folder selected (RFC 3501), and one
		// whose answer nobody waited for cannot be trusted either. Forgetting
		// the old one makes the next write open its folder again rather than
		// assume it is still open.
		s.mu.Lock()
		s.selected = nil
		s.mu.Unlock()
		return provider.FolderStatus{}, s.classify(err)
	}

	status := provider.FolderStatus{
		Name:           name,
		UIDValidity:    data.UIDValidity,
		UIDNext:        data.UIDNext,
		NumMessages:    data.NumMessages,
		HighestModSeq:  data.HighestModSeq,
		ReadOnly:       readOnly,
		PermanentFlags: data.PermanentFlags,
	}
	s.mu.Lock()
	s.selected = &status
	s.selectedReadOnly = readOnly
	s.mu.Unlock()

	if expectUIDValidity != 0 && data.UIDValidity != expectUIDValidity {
		// Returned with the status filled in: the caller resyncs from here
		// rather than paying for another round trip to learn the same thing.
		return status, fmt.Errorf("%w: was %d, now %d",
			provider.ErrUIDValidityChanged, expectUIDValidity, data.UIDValidity)
	}
	return status, nil
}

// selectForWrite makes sure the folder is open read-write before a command
// that changes it. Gmail answers a STORE against an EXAMINEd mailbox with
// NO [READ-ONLY], which is a confusing way to learn this. The session
// remembers which folder is open and how, so a folder already open
// read-write is not selected again.
//
// The folder is re-opened under the UIDVALIDITY it was open with: the
// caller's UIDs were read under that one, and in a folder renumbered
// meanwhile they would name other messages.
func (s *session) selectForWrite(ctx context.Context, name string) error {
	s.mu.Lock()
	current := s.selected
	readOnly := s.selectedReadOnly
	s.mu.Unlock()

	if current != nil && current.Name == name && !readOnly {
		return nil
	}
	var expect uint32
	if current != nil && current.Name == name {
		expect = current.UIDValidity
	}
	_, err := s.Select(ctx, name, false, expect)
	return err
}

func (s *session) Status(ctx context.Context, name string) (provider.FolderStatus, error) {
	options := &imap.StatusOptions{
		NumMessages: true, NumUnseen: true, UIDNext: true, UIDValidity: true,
		HighestModSeq: s.caps.CondStore,
	}
	var data *imap.StatusData
	err := s.run(ctx, opTimeout, func() error {
		var err error
		data, err = s.client.Status(name, options).Wait()
		return err
	})
	if err != nil {
		return provider.FolderStatus{}, s.classify(err)
	}
	return *statusFromData(data), nil
}

func (s *session) Create(ctx context.Context, name string) error {
	err := s.run(ctx, opTimeout, func() error {
		return s.client.Create(name, nil).Wait()
	})
	if err != nil {
		return s.classify(err)
	}
	return nil
}

func statusFromData(d *imap.StatusData) *provider.FolderStatus {
	out := provider.FolderStatus{
		Name:          d.Mailbox,
		UIDValidity:   d.UIDValidity,
		UIDNext:       d.UIDNext,
		HighestModSeq: d.HighestModSeq,
	}
	if d.NumMessages != nil {
		out.NumMessages = *d.NumMessages
	}
	if d.NumUnseen != nil {
		out.NumUnseen = *d.NumUnseen
	}
	return &out
}

func (s *session) UIDs(ctx context.Context, set imap.UIDSet, since time.Time) ([]imap.UID, error) {
	criteria := &imap.SearchCriteria{UID: []imap.UIDSet{set}}
	if !since.IsZero() {
		criteria.Since = since
	}
	// ESEARCH only where it exists: Exchange answers BAD to RETURN, and a BAD
	// here would be read as a broken folder.
	var options *imap.SearchOptions
	if s.caps.ESearch {
		options = &imap.SearchOptions{ReturnAll: true}
	}

	found, err := s.search(ctx, fetchTimeout, criteria, options)
	return found.uids(), err
}

// search runs a SEARCH, and returns what the wire read of its answer, which
// go-imap never sees.
func (s *session) search(ctx context.Context, timeout time.Duration, criteria *imap.SearchCriteria, options *imap.SearchOptions) (numbers, error) {
	err := s.run(ctx, timeout, func() error {
		_, err := s.client.UIDSearch(criteria, options).Wait()
		return err
	})
	if err != nil {
		return numbers{}, s.classify(err)
	}
	return s.wire.result(), nil
}

func (s *session) UIDCount(ctx context.Context, set imap.UIDSet) (uint32, error) {
	if !s.caps.ESearch {
		return 0, fmt.Errorf("%w: ESEARCH is required to count without listing", provider.ErrUnsupported)
	}
	criteria := &imap.SearchCriteria{UID: []imap.UIDSet{set}}
	found, err := s.search(ctx, opTimeout, criteria, &imap.SearchOptions{ReturnCount: true})
	return found.count, err
}

func (s *session) FetchSummaries(ctx context.Context, set imap.UIDSet, changedSince uint64, fn func(provider.Summary) error) error {
	if changedSince > 0 && !s.caps.CondStore {
		return fmt.Errorf("%w: CONDSTORE is required for CHANGEDSINCE", provider.ErrUnsupported)
	}
	options := &imap.FetchOptions{
		UID: true, Flags: true, Envelope: true, InternalDate: true, RFC822Size: true,
		BodyStructure: &imap.FetchItemBodyStructure{Extended: true},
		BodySection:   []*imap.FetchItemBodySection{referencesSection},
		ModSeq:        s.caps.CondStore,
		ChangedSince:  changedSince,
	}

	return handEach(ctx, s, set, options, func(msg *imapclient.FetchMessageData) provider.Summary {
		return summaryFrom(collect(msg))
	}, fn)
}

// handEach runs a FETCH, and hands fn what read makes of each message as it
// comes.
func handEach[T any](ctx context.Context, s *session, set imap.UIDSet, options *imap.FetchOptions,
	read func(*imapclient.FetchMessageData) T, fn func(T) error,
) error {
	// fn is the caller's, who may be gone when the command is left behind (do).
	var mu sync.Mutex
	over := false
	var callbackErr error
	hand := func(v T) {
		mu.Lock()
		defer mu.Unlock()
		if !over && callbackErr == nil {
			callbackErr = fn(v)
		}
	}
	err := s.run(ctx, fetchTimeout, func() error {
		cmd := s.client.Fetch(set, options)
		// Read to its end whatever happens: abandoning a FETCH half-read
		// leaves the connection out of step with the server and every later
		// command answers the wrong question.
		for msg := cmd.Next(); msg != nil; msg = cmd.Next() {
			hand(read(msg))
		}
		return cmd.Close()
	})
	mu.Lock()
	defer mu.Unlock()
	over = true
	if err != nil {
		return s.classify(err)
	}
	return callbackErr
}

// flagOptions is what a FETCH of flags asks for.
func (s *session) flagOptions(changedSince uint64) (*imap.FetchOptions, error) {
	if changedSince > 0 && !s.caps.CondStore {
		return nil, fmt.Errorf("%w: CONDSTORE is required for CHANGEDSINCE", provider.ErrUnsupported)
	}
	return &imap.FetchOptions{
		UID: true, Flags: true, ModSeq: s.caps.CondStore, ChangedSince: changedSince,
	}, nil
}

func (s *session) EachFlags(ctx context.Context, set imap.UIDSet, changedSince uint64, fn func(provider.FlagUpdate) error) error {
	options, err := s.flagOptions(changedSince)
	if err != nil {
		return err
	}
	return handEach(ctx, s, set, options, flagUpdate, fn)
}

func (s *session) FetchFlags(ctx context.Context, set imap.UIDSet, changedSince uint64) ([]provider.FlagUpdate, error) {
	options, err := s.flagOptions(changedSince)
	if err != nil {
		return nil, err
	}
	var out []provider.FlagUpdate
	err = s.run(ctx, fetchTimeout, func() (err error) {
		out, err = flagUpdates(s.client.Fetch(set, options))
		return err
	})
	if err != nil {
		return nil, s.classify(err)
	}
	return out, nil
}

// flagUpdate reads what a FETCH answer says of one message's flags, normalised.
// Nothing else of it is kept.
//
// Every path that reads flags goes through here. Normalising in one place and
// not another would mean the same flag compared differently depending on which
// command happened to read it, which shows up as a message whose read state
// flaps on every pass.
func flagUpdate(msg *imapclient.FetchMessageData) provider.FlagUpdate {
	var up provider.FlagUpdate
	for item := msg.Next(); item != nil; item = msg.Next() {
		switch item := item.(type) {
		case imapclient.FetchItemDataUID:
			up.UID = item.UID
		case imapclient.FetchItemDataModSeq:
			up.ModSeq = item.ModSeq
		case imapclient.FetchItemDataFlags:
			up.Flags = normalizeFlags(item.Flags)
		}
	}
	return up
}

// flagUpdates reads the flags of a few messages, as many as are kept.
func flagUpdates(cmd *imapclient.FetchCommand) ([]provider.FlagUpdate, error) {
	out := []provider.FlagUpdate{}
	kept := 0
	for msg := cmd.Next(); msg != nil; msg = cmd.Next() {
		up := flagUpdate(msg)
		if kept += 64; kept > maxFlagsKept {
			out = nil
			continue
		}
		for _, flag := range up.Flags {
			kept += 16 + len(flag)
		}
		out = append(out, up)
	}
	if err := cmd.Close(); err != nil {
		return nil, err
	}
	if kept > maxFlagsKept {
		return nil, wrap(provider.ErrTemporary, errRefused, "the server listed more flags than are kept")
	}
	return out, nil
}

func (s *session) FetchHeader(ctx context.Context, uid imap.UID) ([]byte, error) {
	section := &imap.FetchItemBodySection{Specifier: imap.PartSpecifierHeader, Peek: true}
	options := &imap.FetchOptions{UID: true, BodySection: []*imap.FetchItemBodySection{section}}

	var header bytes.Buffer
	var found bool
	err := s.run(ctx, fetchTimeout, func() (err error) {
		found, err = readSection(s.client.Fetch(imap.UIDSetNum(uid), options), &header, maxHeader)
		return err
	})
	if err != nil {
		return nil, s.classify(err)
	}
	if !found {
		return nil, fmt.Errorf("%w: uid %d", provider.ErrMessageGone, uid)
	}
	return header.Bytes(), nil
}

func (s *session) FetchPart(ctx context.Context, uid imap.UID, info provider.PartInfo, maxBytes int64) (provider.Part, error) {
	section := &imap.FetchItemBodySection{Part: info.Path, Peek: true}
	return s.fetchSection(ctx, uid, info, section, maxBytes)
}

func (s *session) FetchRaw(ctx context.Context, uid imap.UID, maxBytes int64) (provider.Part, error) {
	section := &imap.FetchItemBodySection{Peek: true}
	info := provider.PartInfo{MIMEType: "message/rfc822"}
	return s.fetchSection(ctx, uid, info, section, maxBytes)
}

// fetchSection reads one body section straight to a temporary file.
//
// Spooling rather than streaming is deliberate. Handing back a reader still
// bound to the connection would keep an IMAP session — and every sync pass for
// that account — busy for as long as the slowest HTTP client took to read a
// thirty megabyte attachment, and a client that simply disappeared would hold
// it until the operation timer fired.
func (s *session) fetchSection(ctx context.Context, uid imap.UID, info provider.PartInfo, section *imap.FetchItemBodySection, maxBytes int64) (provider.Part, error) {
	if err := os.MkdirAll(s.spool, 0o700); err != nil {
		return provider.Part{}, fmt.Errorf("imap: create spool directory: %w", err)
	}
	file, err := os.CreateTemp(s.spool, "part-*")
	if err != nil {
		return provider.Part{}, fmt.Errorf("imap: create spool file: %w", err)
	}
	// Removed on every way out but the one that hands it over, a panic
	// included: a spool file nobody holds is a copy of somebody's mail that
	// stays on disk until the daemon next starts.
	handedOver := false
	defer func() {
		if handedOver {
			return
		}
		//nolint:errcheck // unwinding a failed fetch
		_ = file.Close()
		//nolint:errcheck // unwinding a failed fetch
		_ = os.Remove(file.Name())
	}()

	options := &imap.FetchOptions{UID: true, BodySection: []*imap.FetchItemBodySection{section}}
	var found bool
	err = s.run(ctx, fetchTimeout, func() (err error) {
		found, err = readSection(s.client.Fetch(imap.UIDSetNum(uid), options), file, maxBytes)
		return err
	})
	if err != nil {
		return provider.Part{}, s.classify(err)
	}
	if !found {
		return provider.Part{}, fmt.Errorf("%w: uid %d", provider.ErrMessageGone, uid)
	}
	written, err := file.Seek(0, io.SeekEnd)
	if err == nil {
		_, err = file.Seek(0, io.SeekStart)
	}
	if err != nil {
		return provider.Part{}, fmt.Errorf("imap: rewind spool file: %w", err)
	}
	handedOver = true
	return provider.Part{Info: info, Body: &spooledFile{File: file}, Size: written}, nil
}

// readSection writes to w the one body section cmd asked for, reporting whether
// the server answered with one. What else it says is passed over: the message
// is read to its end, for the connection to be in step, and none of it kept.
func readSection(cmd *imapclient.FetchCommand, w io.Writer, maxBytes int64) (found bool, err error) {
	for msg := cmd.Next(); msg != nil; msg = cmd.Next() {
		for item := msg.Next(); item != nil; item = msg.Next() {
			data, ok := item.(imapclient.FetchItemDataBodySection)
			if !ok || found || len(data.Section.HeaderFields) > 0 {
				continue
			}
			found = true
			if data.Literal == nil {
				// NIL where the section should be: a part path the server no
				// longer has, a message being expunged, or a server's quirk.
				// Not an empty section — served as one, an original would be
				// an empty .eml — but content the server does not have.
				err = fmt.Errorf("%w: the server returned no content (NIL) for the section", provider.ErrMessageGone)
				continue
			}
			var n int64
			if n, err = io.Copy(w, io.LimitReader(data.Literal, maxBytes+1)); n > maxBytes {
				err = fmt.Errorf("%w: the section is larger than %d bytes", provider.ErrTooLarge, maxBytes)
			}
		}
	}
	if ended := cmd.Close(); err == nil {
		err = ended
	}
	return found, err
}

// spooledFile removes itself when the caller is done with it.
type spooledFile struct{ *os.File }

func (f *spooledFile) Close() error {
	name := f.Name()
	err := f.File.Close()
	if rmErr := os.Remove(name); err == nil && rmErr != nil && !os.IsNotExist(rmErr) {
		err = rmErr
	}
	return err
}

func (s *session) StoreFlags(ctx context.Context, set imap.UIDSet, op provider.FlagOp, flags []imap.Flag, unchangedSince uint64) ([]provider.FlagUpdate, error) {
	selected := s.Selected()
	if selected == nil {
		return nil, fmt.Errorf("%w: no folder is selected", provider.ErrFolderNotFound)
	}
	if err := s.selectForWrite(ctx, selected.Name); err != nil {
		return nil, err
	}

	store := &imap.StoreFlags{Op: storeOp(op), Flags: flags}
	var options *imap.StoreOptions
	if unchangedSince > 0 {
		if !s.caps.CondStore {
			return nil, fmt.Errorf("%w: CONDSTORE is required for UNCHANGEDSINCE", provider.ErrUnsupported)
		}
		options = &imap.StoreOptions{UnchangedSince: unchangedSince}
	}

	// The server's echo, not our guess at the outcome: a flag the server
	// refused to set must not appear in the index as set.
	var out []provider.FlagUpdate
	err := s.runWrite(ctx, opTimeout, func() (err error) {
		// STORE answers with a FETCH; not reading it would leave the
		// response in the pipe.
		out, err = flagUpdates(s.client.Store(set, store, options))
		return err
	})
	if err != nil {
		return nil, s.classify(err)
	}
	return out, nil
}

func storeOp(op provider.FlagOp) imap.StoreFlagsOp {
	switch op {
	case provider.FlagAdd:
		return imap.StoreFlagsAdd
	case provider.FlagDel:
		return imap.StoreFlagsDel
	default:
		return imap.StoreFlagsSet
	}
}

func (s *session) Move(ctx context.Context, set imap.UIDSet, dest string) (provider.MoveResult, error) {
	selected := s.Selected()
	if selected == nil {
		return provider.MoveResult{}, fmt.Errorf("%w: no folder is selected", provider.ErrFolderNotFound)
	}
	if !s.caps.Move && !s.caps.UIDPlus {
		// Refused before anything is sent: a COPY followed by a refusal
		// would leave the message in both folders, flagged for deletion in
		// one of them.
		return provider.MoveResult{}, fmt.Errorf(
			"%w: this server has neither MOVE nor UIDPLUS, and a plain EXPUNGE would also delete messages another client flagged",
			provider.ErrUnsupported)
	}
	if err := s.selectForWrite(ctx, selected.Name); err != nil {
		return provider.MoveResult{}, err
	}
	if s.caps.Move {
		result, err := s.moveNative(ctx, set, dest)
		if !errors.Is(err, errMoveGone) || !s.caps.UIDPlus {
			return result, err
		}
	}
	return s.moveByCopy(ctx, set, dest)
}

// errMoveGone is a server that no longer says it has MOVE.
var errMoveGone = fmt.Errorf("%w: the server took back that it has MOVE", provider.ErrUnsupported)

func (s *session) moveNative(ctx context.Context, set imap.UIDSet, dest string) (provider.MoveResult, error) {
	var data *imapclient.MoveData
	err := s.runWrite(ctx, opTimeout, func() (err error) {
		// Asked again, of what go-imap goes by: without MOVE it would send a
		// COPY, a STORE and an EXPUNGE that may name no message (moveByCopy).
		if !s.client.Caps().Has(imap.CapMove) {
			return errMoveGone
		}
		data, err = s.client.Move(set, dest).Wait()
		return err
	})
	if err != nil {
		return provider.MoveResult{}, s.classify(err)
	}
	return moveResultFrom(data, set), nil
}

// moveByCopy is the fallback where MOVE is absent: COPY, STORE \Deleted and
// UID EXPUNGE of exactly the UIDs moved. Move has already made sure there is
// UIDPLUS; a blanket EXPUNGE would remove every message in the folder flagged
// \Deleted, including ones another client flagged and has not expunged yet,
// and losing somebody else's mail to implement "archive" is not a trade worth
// making.
//
// Once the COPY has been made the rest follows whatever the caller does: a
// caller that left, or whose deadline passed, between the steps would leave
// the message in both folders, flagged for deletion in one of them. Each
// step is still bounded by the operation timeout.
func (s *session) moveByCopy(ctx context.Context, set imap.UIDSet, dest string) (provider.MoveResult, error) {
	result, err := s.copyTo(ctx, set, dest)
	if err != nil {
		return provider.MoveResult{}, err
	}
	rest := context.WithoutCancel(ctx)
	if _, err := s.StoreFlags(rest, set, provider.FlagAdd, []imap.Flag{imap.FlagDeleted}, 0); err != nil {
		return provider.MoveResult{}, err
	}
	err = s.runWrite(rest, opTimeout, func() error { return s.client.UIDExpunge(set).Close() })
	if err != nil {
		return provider.MoveResult{}, s.classify(err)
	}
	return result, nil
}

func (s *session) Copy(ctx context.Context, set imap.UIDSet, dest string) (provider.MoveResult, error) {
	if s.Selected() == nil {
		return provider.MoveResult{}, fmt.Errorf("%w: no folder is selected", provider.ErrFolderNotFound)
	}
	// A COPY changes nothing where it copies from, so a folder opened
	// read-only will do.
	return s.copyTo(ctx, set, dest)
}

func (s *session) copyTo(ctx context.Context, set imap.UIDSet, dest string) (provider.MoveResult, error) {
	var data *imap.CopyData
	err := s.runWrite(ctx, opTimeout, func() error {
		var err error
		data, err = s.client.Copy(set, dest).Wait()
		return err
	})
	if err != nil {
		return provider.MoveResult{}, s.classify(err)
	}
	result := provider.MoveResult{}
	if data != nil {
		result.DestUIDValidity = data.UIDValidity
		result.Mapping = uidMapping(set, data.SourceUIDs, data.DestUIDs)
	}
	return result, nil
}

func (s *session) SearchMessageID(ctx context.Context, messageID string) ([]imap.UID, error) {
	id := strings.Trim(strings.TrimSpace(messageID), "<>")
	if id == "" {
		return nil, nil
	}
	// HEADER matches a substring of the field, so the brackets are part of
	// what is searched for: "a@b" alone would also find "<xa@b>".
	criteria := &imap.SearchCriteria{Header: []imap.SearchCriteriaHeaderField{{Key: "Message-ID", Value: "<" + id + ">"}}}
	var options *imap.SearchOptions
	if s.caps.ESearch {
		options = &imap.SearchOptions{ReturnAll: true}
	}
	found, err := s.search(ctx, opTimeout, criteria, options)
	return found.uids(), err
}

func moveResultFrom(data *imapclient.MoveData, asked imap.UIDSet) provider.MoveResult {
	if data == nil {
		return provider.MoveResult{}
	}
	out := provider.MoveResult{DestUIDValidity: data.UIDValidity}
	// MoveData carries number sets rather than UID sets, so this is only
	// meaningful when the server actually answered with COPYUID.
	source, sourceOK := data.SourceUIDs.(imap.UIDSet)
	dest, destOK := data.DestUIDs.(imap.UIDSet)
	if sourceOK && destOK {
		out.Mapping = uidMapping(asked, source, dest)
	}
	return out
}

// uidMapping pairs source and destination UIDs positionally, which is how
// COPYUID defines them — but only as go-imap hands them over: each set parsed
// into sorted, merged ranges ("11,10" is read as 10:11), so of several UIDs
// the pairing is the ascending one, not necessarily the server's. The sets
// are right; the pairing is exact only for one UID (MoveResult.Paired).
//
// asked is what was to be moved or copied. A server that names more messages
// than that has given no pairing: the change was made all the same.
func uidMapping(asked, source, dest imap.UIDSet) map[imap.UID]imap.UID {
	all, ok := uidsOf(asked, maxFolder)
	from, okFrom := uidsOf(source, len(all))
	to, okTo := uidsOf(dest, len(all))
	if !ok || !okFrom || !okTo || len(from) != len(to) {
		return nil
	}
	out := make(map[imap.UID]imap.UID, len(from))
	for i := range from {
		out[from[i]] = to[i]
	}
	return out
}

func (s *session) Append(ctx context.Context, folder string, r io.Reader, size int64, flags []imap.Flag, t time.Time) (provider.AppendResult, error) {
	if s.caps.AppendLimit > 0 && size > s.caps.AppendLimit {
		return provider.AppendResult{}, fmt.Errorf("%w: %d bytes, the server accepts %d",
			provider.ErrTooLarge, size, s.caps.AppendLimit)
	}
	options := &imap.AppendOptions{Flags: flags, Time: t}

	var data *imap.AppendData
	err := s.run(ctx, fetchTimeout, func() error {
		cmd := s.client.Append(folder, size, options)
		if _, err := io.Copy(cmd, r); err != nil {
			//nolint:errcheck // the copy error is the one to report
			_ = cmd.Close()
			return err
		}
		if err := cmd.Close(); err != nil {
			return err
		}
		var err error
		data, err = cmd.Wait()
		return err
	})
	if err != nil {
		return provider.AppendResult{}, s.classify(err)
	}
	if data == nil {
		return provider.AppendResult{}, nil
	}
	return provider.AppendResult{UID: data.UID, UIDValidity: data.UIDValidity}, nil
}

func (s *session) Idle(ctx context.Context) (provider.IdleHandle, error) {
	if s.role != provider.RoleIdle {
		return nil, fmt.Errorf("imap: only the %s session may idle, not %s", provider.RoleIdle, s.role)
	}
	if !s.caps.Idle {
		return nil, fmt.Errorf("%w: the server does not advertise IDLE", provider.ErrUnsupported)
	}
	// Bounded, since go-imap waits for good for a server that never says to go
	// ahead; and as a change is, since one that did is idling, whoever left.
	var cmd *imapclient.IdleCommand
	err := s.runWrite(ctx, noopTimeout, func() (err error) {
		cmd, err = s.client.Idle()
		return err
	})
	if err != nil {
		return nil, s.classify(err)
	}
	return &idleHandle{session: s, cmd: cmd}, nil
}

type idleHandle struct {
	session *session
	cmd     *imapclient.IdleCommand
	once    sync.Once
	err     error
}

func (h *idleHandle) Stop() error {
	h.once.Do(func() {
		err := h.session.do(func() error {
			if err := h.cmd.Close(); err != nil {
				return err
			}
			return h.cmd.Wait()
		})
		if err != nil {
			h.err = h.session.classify(err)
		}
	})
	return h.err
}

func (s *session) Noop(ctx context.Context) error {
	err := s.run(ctx, noopTimeout, func() error { return s.client.Noop().Wait() })
	if err != nil {
		return s.classify(err)
	}
	return nil
}

func (s *session) Close() error {
	var err error
	s.closeOnce.Do(func() {
		s.closedHere(wrap(provider.ErrConnClosed, net.ErrClosed, "the connection was closed on this side"))
		// A polite logout, briefly: a server that will not answer must not
		// hold up a shutdown.
		if !s.closed() {
			done := make(chan struct{})
			go func() {
				defer close(done)
				defer s.recovered("logging out")
				// A courtesy. A server that will not answer must not hold up
				// a shutdown, which is what the timeout below is for.
				//nolint:errcheck // best-effort politeness
				_ = s.client.Logout().Wait()
			}()
			select {
			case <-done:
			case <-time.After(2 * time.Second):
			}
		}
		s.hangUp()
		if err = s.readerEnded(); errors.Is(err, net.ErrClosed) {
			err = nil
		}
		s.eventsMu.Lock()
		s.eventsOver = true
		close(s.events)
		s.eventsMu.Unlock()
	})
	return err
}

// logger is where this connection logs: with its account, and its role.
func (s *session) logger() *slog.Logger {
	log := s.log
	if log == nil {
		log = slog.Default()
	}
	return log.With("role", string(s.role))
}

// recovered is what every goroutine and timer of a connection defers. A panic
// there would otherwise end the daemon and every other account's connection
// with it: it is said in the log, by its type and stack (obs.Panicked), and
// the connection ends, since nobody knows what state it was left in.
func (s *session) recovered(doing string) {
	if p := recover(); p != nil {
		//nolint:errcheck // for whoever waits, and nobody does here
		_ = s.panicked(doing, p)
	}
}

// panicked is recovered with the panic in hand, for a goroutine somebody
// waits on, and what that somebody is told.
func (s *session) panicked(doing string, p any) error {
	obs.Panicked(s.logger(), "a connection panicked and is ended", p, "doing", doing)
	s.closedHere(errPanicked)
	s.hangUp()
	return errPanicked
}

// errPanicked is a connection a panic of this side ended.
var errPanicked = wrap(provider.ErrConnClosed, errors.New("imap: a panic ended the connection"),
	"the connection ended in a panic")

func (s *session) Closed() <-chan struct{} { return s.wire.closed }

func (s *session) closed() bool {
	select {
	case <-s.wire.closed:
		return true
	default:
		return false
	}
}

// errNoAnswer is a connection the operation timer closed.
var errNoAnswer = wrap(provider.ErrConnClosed, errors.New("imap: the operation timer closed the connection"),
	"the server did not answer in time")

// closedHere records that this side is closing the connection, and why,
// unless it already has. A command failing and Closed firing after it are
// then not the server hanging up, though go-imap reports them the same way.
func (s *session) closedHere(cause error) {
	s.closedMu.Lock()
	defer s.closedMu.Unlock()
	if s.closedBy == nil {
		s.closedBy = cause
	}
}

// endedBy is what this side recorded, and nil when it has nothing.
func (s *session) endedBy() error {
	s.closedMu.Lock()
	defer s.closedMu.Unlock()
	return s.closedBy
}

// CloseCause is what this side recorded closing the connection for, or else
// what go-imap's reader stopped on; nothing at all is the server hanging up
// between responses.
func (s *session) CloseCause() error {
	if !s.closed() {
		return nil
	}
	if own := s.endedBy(); own != nil {
		return own
	}
	err := s.readerEnded()
	if err == nil || errors.Is(err, net.ErrClosed) {
		return wrap(provider.ErrServerEnded, io.EOF, "the server closed the connection")
	}
	cause := classify(err, nil)
	if !errors.Is(cause, provider.ErrConnClosed) {
		// What nothing there knows reads as a command that failed; the
		// connection is gone all the same.
		cause = wrap(provider.ErrConnClosed, err, "the connection failed")
	}
	return s.classify(cause)
}

// readerEnded is what go-imap's reader stopped on, once the connection has
// closed. go-imap hands that out only from Close, which waits for its reader,
// and that may be waiting for somebody who left (do): not for long, here.
func (s *session) readerEnded() error {
	select {
	case <-s.client.Closed():
		return s.client.Close()
	case <-time.After(abandonAfter):
		return nil
	}
}

// referencesSection is BODY.PEEK[HEADER.FIELDS (REFERENCES)]: the one
// threading header ENVELOPE leaves out. PEEK, because a summary fetch must
// never mark anything read.
var referencesSection = &imap.FetchItemBodySection{
	Specifier: imap.PartSpecifierHeader, HeaderFields: []string{"References"}, Peek: true,
}

// collect reads one message of a FETCH of summaries, and of its body sections
// the one that was asked for, whose length the wire has bounded.
func collect(msg *imapclient.FetchMessageData) *imapclient.FetchMessageBuffer {
	buf := &imapclient.FetchMessageBuffer{SeqNum: msg.SeqNum}
	for {
		switch item := msg.Next().(type) {
		case nil:
			return buf
		case imapclient.FetchItemDataUID:
			buf.UID = item.UID
		case imapclient.FetchItemDataModSeq:
			buf.ModSeq = item.ModSeq
		case imapclient.FetchItemDataFlags:
			buf.Flags = item.Flags
		case imapclient.FetchItemDataEnvelope:
			buf.Envelope = item.Envelope
		case imapclient.FetchItemDataInternalDate:
			buf.InternalDate = item.Time
		case imapclient.FetchItemDataRFC822Size:
			buf.RFC822Size = item.Size
		case imapclient.FetchItemDataBodyStructure:
			buf.BodyStructure = item.BodyStructure
		case imapclient.FetchItemDataBodySection:
			if item.Literal == nil || len(buf.BodySection) > 0 || !item.MatchCommand(referencesSection) {
				continue
			}
			section := make([]byte, min(item.Literal.Size(), maxReferences+4))
			if _, err := io.ReadFull(item.Literal, section); err == nil {
				buf.BodySection = append(buf.BodySection, imapclient.FetchBodySectionBuffer{Section: item.Section, Bytes: section})
			}
		}
	}
}

// normalizeFlags lowercases flags for comparison.
//
// Flags are case-insensitive per the RFC and servers disagree in practice:
// the in-process test server lowercases them, Gmail does not. Comparing raw
// strings would make a flag look changed on every pass.
func normalizeFlags(flags []imap.Flag) []imap.Flag {
	if len(flags) == 0 {
		return nil
	}
	out := make([]imap.Flag, 0, len(flags))
	for _, f := range flags {
		out = append(out, imap.Flag(strings.ToLower(string(f))))
	}
	return out
}
