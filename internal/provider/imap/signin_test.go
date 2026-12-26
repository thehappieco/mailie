package imap_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	goimap "github.com/emersion/go-imap/v2"

	"github.com/thehappieco/mailie/internal/provider"
	imapprovider "github.com/thehappieco/mailie/internal/provider/imap"
	"github.com/thehappieco/mailie/internal/provider/providertest"
)

// Opening a connection to a server that misbehaves while it is signed in to:
// one that repeats what it was sent, one that goes silent, and one that says
// IMAP is turned off for the account.

// awkward is a password that has to be quoted in a LOGIN command, in parts no
// other text here holds.
const awkward = `quartz"violin\marble-saffron`

const scriptedGreeting = "* OK [CAPABILITY IMAP4rev1] scripted"

// scriptedMailbox is a mailbox of kind on a scripted server, with a password
// or, for a provider's, a token.
func scriptedMailbox(t *testing.T, kind provider.Kind, srv *providertest.ScriptedIMAP) *imapprovider.Mailbox {
	t.Helper()
	creds := provider.Credentials{User: "ana@mail.example", Password: awkward}
	if kind != provider.KindIMAP {
		creds = provider.Credentials{User: "ana@mail.example", Tokens: providertest.NewTokenSource("first", "second")}
	}
	return scriptedMailboxWith(t, provider.Config{Kind: kind, IMAPAddr: srv.Addr, Credentials: creds})
}

func scriptedMailboxWith(t *testing.T, cfg provider.Config) *imapprovider.Mailbox {
	t.Helper()
	cfg.SpoolDir, cfg.AllowInsecureAuth = t.TempDir(), true
	mb, err := imapprovider.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return mb
}

// everythingIn is all an error says, however it is printed and however deep
// it is opened.
func everythingIn(err error) string {
	if err == nil {
		return ""
	}
	said := fmt.Sprintf("%v\n%+v\n%#v\n", err, err, err)
	switch e := err.(type) { //nolint:errorlint // each link of the chain is opened by itself
	case interface{ Unwrap() error }:
		said += everythingIn(e.Unwrap())
	case interface{ Unwrap() []error }:
		for _, inner := range e.Unwrap() {
			said += everythingIn(inner)
		}
	}
	return said
}

func TestARefusedPasswordLoginKeepsNoWordOfTheServers(t *testing.T) {
	for _, c := range []struct {
		name, greeting string
		answer         func(tag, command string) string
		want           string // what ServerReply gives
		class          error
	}{
		{"a tagged NO", scriptedGreeting, providertest.RepeatsLogin("NO"), "imap: NO", provider.ErrAuthFailed},
		{"a tagged BAD", scriptedGreeting, providertest.RepeatsLogin("BAD"), "imap: BAD", nil},
		{"a code this client knows", scriptedGreeting, providertest.RepeatsLogin("NO [AUTHENTICATIONFAILED]"),
			"imap: NO [AUTHENTICATIONFAILED]", provider.ErrAuthFailed},
		{"a code of the server's own", scriptedGreeting, providertest.RepeatsLogin("NO [marble-saffron]"),
			"imap: NO", provider.ErrAuthFailed},
		{"a line that is no IMAP, begun with the end of it", scriptedGreeting, func(_, command string) string {
			return strings.Trim(command[strings.LastIndex(command, `\`)+1:], `"`) + " was refused\r\n"
		}, "", nil},
		{"a goodbye", scriptedGreeting, func(_, command string) string {
			return "* BYE " + command + "\r\n"
		}, "", nil},
		{"after it took the login", "* OK [CAPABILITY IMAP4rev1 ENABLE UTF8=ACCEPT] scripted", func() func(tag, command string) string {
			var login string
			return func(tag, command string) string {
				switch {
				case strings.HasPrefix(command, "LOGIN"):
					login = command
					return tag + " OK welcome\r\n"
				case strings.HasPrefix(command, "CAPABILITY"):
					return "* CAPABILITY IMAP4rev1 ENABLE UTF8=ACCEPT\r\n" + tag + " OK done\r\n"
				default:
					return tag + " NO not after " + login + "\r\n"
				}
			}
		}(), "imap: NO", nil},
	} {
		t.Run(c.name, func(t *testing.T) {
			srv := providertest.NewScriptedIMAP(t, c.greeting, c.answer)
			ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			sess, err := scriptedMailbox(t, provider.KindIMAP, srv).Open(ctx, provider.RoleSync)
			if err == nil {
				_ = sess.Close()
				t.Fatal("the login was taken")
			}
			if ctx.Err() != nil {
				t.Fatalf("the server's answer was not read: %v", err)
			}
			sent := strings.Join(srv.Commands(), "\n")
			if len(providertest.PartsOf(awkward, sent)) != 4 {
				t.Fatalf("the server was not sent the password: %q", sent)
			}
			if c.class != nil && !errors.Is(err, c.class) {
				t.Errorf("the refusal is %v, want %v", err, c.class)
			}
			reply := provider.ServerReply(err)
			if reply != c.want {
				t.Errorf("ServerReply = %q, want %q", reply, c.want)
			}
			if found := providertest.PartsOf(awkward, reply+everythingIn(err)); len(found) > 0 {
				t.Errorf("the error holds %q of the password:\n%s", found, everythingIn(err))
			}
			srv.WaitClosed(t)
		})
	}
}

// rawServer is a server on loopback that does with each connection what serve
// does, and nothing more: for what a scripted one cannot be told, which
// always greets, and answers or stays. heard is everything it was sent.
func rawServer(t *testing.T, serve func(conn net.Conn, r *bufio.Reader)) (addr string, heard *lockedBuffer) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	heard = &lockedBuffer{}
	var serving sync.WaitGroup
	serving.Go(func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			serving.Go(func() {
				defer func() { _ = conn.Close() }()
				_ = conn.SetDeadline(time.Now().Add(20 * time.Second))
				serve(conn, bufio.NewReader(io.TeeReader(conn, heard)))
			})
		}
	})
	t.Cleanup(func() {
		_ = ln.Close()
		serving.Wait()
	})
	return ln.Addr().String(), heard
}

// leftUnseen is a context that says it ended once gone is set, and wakes
// nobody who waits for it: a caller that left at a moment of the test's
// choosing, noticed at the next question.
type leftUnseen struct {
	context.Context
	gone atomic.Bool
}

func (c *leftUnseen) Err() error {
	if c.gone.Load() {
		return context.Canceled
	}
	return c.Context.Err()
}

func TestALoginSentAndNeverAnsweredIsToldFromOneNeverSent(t *testing.T) {
	// Whoever counts wrong passwords counts one that was sent and got no
	// answer: a caller could otherwise leave right before each, or a server
	// hang up on a wrong one, and nothing would be counted. A login the
	// server answered, or never saw, is told from it: one is sent only to a
	// server that greeted as IMAP does, so whatever else listens there, or
	// hangs up instead, never sees the password and costs nobody a try.
	silent := func(string, string) string { return "" }
	// says is a server that begins with said, and then listens; closes one
	// that hangs up instead.
	says := func(said string) func(net.Conn, *bufio.Reader) {
		return func(conn net.Conn, r *bufio.Reader) {
			_, _ = io.WriteString(conn, said)
			_, _ = io.Copy(io.Discard, r)
		}
	}
	closes := func(said string) func(net.Conn, *bufio.Reader) {
		return func(conn net.Conn, _ *bufio.Reader) { _, _ = io.WriteString(conn, said) }
	}
	deadline := func(ctx context.Context) (context.Context, context.CancelFunc) {
		return context.WithTimeout(ctx, time.Second)
	}
	patient := func(ctx context.Context) (context.Context, context.CancelFunc) {
		return context.WithTimeout(ctx, 20*time.Second)
	}
	scripted := func(answer func(tag, command string) string) func(*testing.T) (string, func() string) {
		return func(t *testing.T) (string, func() string) {
			srv := providertest.NewScriptedIMAP(t, scriptedGreeting, answer)
			return srv.Addr, func() string { return strings.Join(srv.Commands(), "\n") }
		}
	}
	raw := func(serve func(net.Conn, *bufio.Reader)) func(*testing.T) (string, func() string) {
		return func(t *testing.T) (string, func() string) {
			addr, heard := rawServer(t, serve)
			return addr, heard.String
		}
	}
	for _, c := range []struct {
		name   string
		server func(*testing.T) (addr string, heard func() string)
		// ends is the caller's context; leaves is a caller that goes once the
		// server has heard the login, and early one that goes while it dials
		// and is noticed once it has.
		ends          func(context.Context) (context.Context, context.CancelFunc)
		leaves, early bool
		tls           bool
		sent          bool // whether the server was sent the password
		want          bool // whether it is ErrLoginUnanswered
		is            error
	}{
		{name: "a server that never greets", ends: deadline, is: provider.ErrConnClosed, server: raw(says(""))},
		{name: "gone before it greets", ends: patient, is: provider.ErrServerEnded, server: raw(closes(""))},
		{name: "a goodbye for a greeting", ends: patient, is: provider.ErrServerEnded,
			server: raw(closes("* BYE Too many connections\r\n"))},
		{name: "a goodbye that speaks of a credential", ends: patient, is: provider.ErrServerEnded,
			server: raw(says("* BYE [AUTHENTICATIONFAILED] invalid credentials\r\n"))},
		{name: "POP3", ends: patient, is: provider.ErrConnClosed, server: raw(says("+OK POP3 ready\r\n"))},
		{name: "SMTP", ends: patient, is: provider.ErrConnClosed, server: raw(says("220 mail.example ESMTP\r\n"))},
		{name: "HTTP", ends: patient, is: provider.ErrConnClosed, server: raw(says("HTTP/1.1 400 Bad Request\r\n\r\n"))},
		{name: "silent after the login", ends: deadline, sent: true, want: true, is: provider.ErrConnClosed,
			server: scripted(silent)},
		{name: "gone after the login", ends: patient, sent: true, want: true, is: provider.ErrServerEnded,
			server: raw(func(conn net.Conn, r *bufio.Reader) {
				_, _ = io.WriteString(conn, scriptedGreeting+"\r\n")
				_, _ = r.ReadString('\n')
			})},
		{name: "gone after the login with a goodbye", ends: patient, sent: true, want: true, is: provider.ErrServerEnded,
			server: scripted(func(string, string) string { return "* BYE no more\r\n" })},
		{name: "answered with what is no IMAP", ends: patient, sent: true, want: true, is: provider.ErrConnClosed,
			server: scripted(func(string, string) string { return "!!\r\n" })},
		{name: "answered with what is no IMAP, and speaks of a credential", ends: patient, sent: true, want: true,
			is: provider.ErrConnClosed, server: scripted(func(string, string) string { return "* AUTHENTICATIONFAILED\r\n" })},
		{name: "a caller that leaves", ends: patient, leaves: true, sent: true, want: true, is: context.Canceled,
			server: scripted(silent)},
		{name: "a tagged NO", ends: patient, sent: true, is: provider.ErrAuthFailed,
			server: scripted(func(tag, _ string) string { return tag + " NO sorry\r\n" })},
		{name: "a tagged NO and gone", ends: patient, sent: true, is: provider.ErrAuthFailed,
			server: raw(func(conn net.Conn, r *bufio.Reader) {
				_, _ = io.WriteString(conn, scriptedGreeting+"\r\n")
				line, _ := r.ReadString('\n')
				tag, _, _ := strings.Cut(line, " ")
				_, _ = io.WriteString(conn, tag+" NO sorry\r\n")
			})},
		{name: "a tagged BAD", ends: patient, sent: true, is: provider.ErrAuthFailed,
			server: scripted(func(tag, _ string) string { return tag + " BAD what\r\n" })},
		// go-imap asks for the capabilities by itself once signed in, so our
		// own next command may be answered with the goodbye or find the
		// connection closed already.
		{name: "taken, and gone at the next command", ends: patient, sent: true, is: provider.ErrConnClosed,
			server: scripted(func(tag, command string) string {
				if strings.HasPrefix(command, "LOGIN") {
					return tag + " OK in\r\n"
				}
				return "* BYE no more\r\n"
			})},
		{name: "a caller already gone", server: scripted(silent), is: context.Canceled,
			ends: func(ctx context.Context) (context.Context, context.CancelFunc) {
				ctx, cancel := context.WithCancel(ctx)
				cancel()
				return ctx, cancel
			}},
		{name: "a caller gone before the login", server: scripted(silent), ends: patient, early: true, is: context.Canceled},
		{name: "nobody there", ends: patient, is: provider.ErrConnClosed,
			server: func(t *testing.T) (string, func() string) {
				ln, err := net.Listen("tcp", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				_ = ln.Close()
				return ln.Addr().String(), func() string { return "" }
			}},
		{name: "a connection never secured", ends: patient, tls: true,
			server: raw(func(_ net.Conn, r *bufio.Reader) { _, _ = r.ReadByte() })},
	} {
		t.Run(c.name, func(t *testing.T) {
			addr, heard := c.server(t)
			ctx, cancel := c.ends(t.Context())
			defer cancel()
			left := &leftUnseen{Context: ctx}
			mb, err := imapprovider.New(provider.Config{
				Kind: provider.KindIMAP, IMAPAddr: addr, SpoolDir: t.TempDir(), AllowInsecureAuth: !c.tls,
				Credentials: provider.Credentials{User: "ana@mail.example", Password: awkward},
				DialControl: func(string, string, syscall.RawConn) error {
					left.gone.Store(c.early)
					return nil
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			sent := func() bool { return len(providertest.PartsOf(awkward, heard())) == 4 }
			if c.leaves {
				go func() {
					for !sent() && ctx.Err() == nil {
						time.Sleep(time.Millisecond)
					}
					cancel()
				}()
			}
			sess, err := mb.Open(left, provider.RoleInteractive)
			if err == nil {
				_ = sess.Close()
				t.Fatal("the login was taken")
			}
			if sent() != c.sent {
				t.Fatalf("whether the server was sent the password: %v, want %v (%v)", sent(), c.sent, err)
			}
			if got := errors.Is(err, provider.ErrLoginUnanswered); got != c.want {
				t.Errorf("%v (class %s) is a login never answered: %v, want %v", err, provider.Class(err), got, c.want)
			}
			if c.is != nil && !errors.Is(err, c.is) {
				t.Errorf("%v (class %s) lost what the connection failed with, want %v", err, provider.Class(err), c.is)
			}
			if refused := errors.Is(err, provider.ErrAuthFailed); refused != errors.Is(c.is, provider.ErrAuthFailed) {
				t.Errorf("%v (class %s) is said to refuse the password: %v", err, provider.Class(err), refused)
			}
			// What a log line and a person's answer are made of is the
			// connection's own failure, as before.
			if class := provider.Class(err); c.want && (class == "other" || strings.Contains(err.Error(), "never answered")) {
				t.Errorf("it is said as %q, class %s", err, class)
			}
			if found := providertest.PartsOf(awkward, provider.ServerReply(err)+everythingIn(err)); len(found) > 0 {
				t.Errorf("the error holds %q of the password:\n%s", found, everythingIn(err))
			}
		})
	}
}

func TestNoLaterCommandOfAPasswordMailboxKeepsTheServersWords(t *testing.T) {
	// A server that lost its place answers a command with what it makes of
	// the login before it.
	var login string
	srv := providertest.NewScriptedIMAP(t, scriptedGreeting, func(tag, command string) string {
		switch {
		case strings.HasPrefix(command, "LOGIN"):
			login = command
			return tag + " OK [CAPABILITY IMAP4rev1] in\r\n"
		case strings.HasPrefix(command, "CAPABILITY"):
			return "* CAPABILITY IMAP4rev1\r\n" + tag + " OK done\r\n"
		case strings.HasPrefix(command, "UID FETCH"):
			return login + "\r\n" // no IMAP at all, which ends the connection
		case strings.HasPrefix(command, "SELECT"), strings.HasPrefix(command, "EXAMINE"):
			return tag + " NO [NONEXISTENT] out of step after " + login + "\r\n"
		}
		return tag + " BAD out of step after " + login + "\r\n"
	})
	sess, err := scriptedMailbox(t, provider.KindIMAP, srv).Open(t.Context(), provider.RoleSync)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sess.Close() }()
	set := goimap.UIDSetNum(1)
	for _, c := range []struct {
		name string
		do   func() error
		want string // what ServerReply gives
		is   error
	}{
		{"LIST", func() error { _, err := sess.ListFolders(t.Context(), false); return err }, "imap: BAD", nil},
		{"SELECT", func() error { _, err := sess.Select(t.Context(), "Archive", true, 0); return err },
			"imap: NO [NONEXISTENT]", provider.ErrFolderNotFound},
		{"FETCH", func() error {
			return sess.FetchSummaries(t.Context(), set, 0, func(provider.Summary) error { return nil })
		}, "", nil},
		{"a command after the connection ended", func() error { return sess.Noop(t.Context()) }, "", provider.ErrConnClosed},
		{"why the connection ended", sess.CloseCause, "", provider.ErrConnClosed},
	} {
		err := c.do()
		if err == nil {
			t.Fatalf("%s was taken", c.name)
		}
		if c.is != nil && !errors.Is(err, c.is) {
			t.Errorf("%s is %v, want %v", c.name, err, c.is)
		}
		if got := provider.ServerReply(err); got != c.want {
			t.Errorf("%s: ServerReply = %q, want %q", c.name, got, c.want)
		}
		if found := providertest.PartsOf(awkward, provider.ServerReply(err)+everythingIn(err)); len(found) > 0 {
			t.Errorf("%s holds %q of the password:\n%s", c.name, found, everythingIn(err))
		}
	}
}

func TestACallersOwnFailureComesBackAsItIsFromAPasswordMailbox(t *testing.T) {
	// Leaving out the server's words must not leave out what this side says.
	srv := providertest.NewScriptedIMAP(t, scriptedGreeting, func(tag, command string) string {
		if strings.HasPrefix(command, "UID FETCH") {
			return "* 1 FETCH (UID 1 FLAGS ())\r\n" + tag + " OK done\r\n"
		}
		return tag + " OK done\r\n"
	})
	sess, err := scriptedMailbox(t, provider.KindIMAP, srv).Open(t.Context(), provider.RoleSync)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sess.Close() }()
	mine := errors.New("the index could not take it")
	err = sess.FetchSummaries(t.Context(), goimap.UIDSetNum(1), 0, func(provider.Summary) error { return mine })
	if !errors.Is(err, mine) {
		t.Errorf("the caller's failure came back as %v", err)
	}
	if _, err := sess.FetchPart(t.Context(), 1, provider.PartInfo{Path: []int{1}}, 1<<10); !errors.Is(err, provider.ErrMessageGone) {
		t.Errorf("a part the server does not have is %v, want ErrMessageGone", err)
	}
}

func TestTheRawTraceHoldsNoLoginWithAPassword(t *testing.T) {
	for _, status := range []string{"NO", "OK"} {
		t.Run(status, func(t *testing.T) {
			srv := providertest.NewScriptedIMAP(t, scriptedGreeting, providertest.RepeatsLogin(status))
			var trace lockedBuffer
			sess, err := scriptedMailboxWith(t, provider.Config{
				Kind: provider.KindIMAP, IMAPAddr: srv.Addr, DebugWriter: &trace,
				Credentials: provider.Credentials{User: "ana@mail.example", Password: awkward},
			}).Open(t.Context(), provider.RoleSync)
			if (err == nil) != (status == "OK") {
				t.Fatalf("Open: %v", err)
			}
			if err == nil {
				if _, err := sess.ListFolders(t.Context(), false); err != nil {
					t.Fatal(err)
				}
				_ = sess.Close()
			}
			srv.WaitClosed(t)
			said := trace.String()
			if found := providertest.PartsOf(awkward, said); len(found) > 0 {
				t.Errorf("the trace holds %q of the password:\n%s", found, said)
			}
			if !strings.Contains(said, "left out of this trace") || strings.Contains(said, "LIST") != (status == "OK") {
				t.Errorf("the trace does not say what it leaves out, or leaves out what follows a login:\n%s", said)
			}
		})
	}
}

// lockedBuffer is a buffer that a connection's two sides write at once.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestARefusedTokenLoginKeepsTheProvidersWords(t *testing.T) {
	// The provider's own servers, and a token that lasts an hour: what they
	// say is all there is to tell one refusal from another.
	srv := providertest.NewScriptedIMAP(t, "* OK [CAPABILITY IMAP4rev1 AUTH=XOAUTH2 SASL-IR] scripted", func(tag, _ string) string {
		return tag + " NO AUTHENTICATE failed for a reason of theirs.\r\n"
	})
	_, err := scriptedMailbox(t, provider.KindMicrosoft, srv).Open(t.Context(), provider.RoleSync)
	if !errors.Is(err, provider.ErrNeedsReauth) {
		t.Fatalf("a refused token: %v, want ErrNeedsReauth", err)
	}
	if got, want := provider.ServerReply(err), "imap: NO AUTHENTICATE failed for a reason of theirs."; got != want {
		t.Errorf("ServerReply = %q, want %q", got, want)
	}
}

func TestARefusedSubmissionLoginKeepsNoWordOfTheServers(t *testing.T) {
	// The last two begin as this side's own failures do, which keep their
	// cause.
	for _, refusal := range []string{
		"535 5.7.8 command refused:", "535 command refused:", "454 4.7.0 command refused:",
		"501 5.5.2 command refused:", "500 command refused:",
		"535 5.7.8 this server does not support STARTTLS:", "535 5.7.8 this server does not support SMTP AUTH:",
	} {
		t.Run(refusal, func(t *testing.T) {
			server := startSubmission(t, plainText, nil)
			server.refuseAuth(refusal)
			err := submit(t, provider.Config{
				SMTPHost: "127.0.0.1", SMTPPort: server.port, AllowInsecureAuth: true,
				Credentials: provider.Credentials{User: "ana@mail.example", Password: awkward},
			})
			if err == nil {
				t.Fatal("the submission was taken")
			}
			sent := server.refusedAuth()
			_, encoded, _ := strings.Cut(strings.TrimPrefix(sent, "AUTH "), " ")
			if plain, derr := base64.StdEncoding.DecodeString(encoded); derr != nil || !strings.Contains(string(plain), awkward) {
				t.Fatalf("the server was sent %q (%v)", sent, derr)
			}
			if errors.Is(err, provider.ErrInsecure) || errors.Is(err, provider.ErrAuthUnsupported) {
				t.Errorf("a refused login is %v (class %s), by the server's own words", err, provider.Class(err))
			}
			said := everythingIn(err) + provider.ServerReply(err)
			if strings.Contains(said, encoded) || len(providertest.PartsOf(awkward, said)) > 0 {
				t.Errorf("the error holds the password as it was sent:\n%s", said)
			}
		})
	}
}

// signsInThenSilent is a server that takes the login and answers nothing
// from the command that starts with silentAt on.
func signsInThenSilent(caps, silentAt string) func(tag, command string) string {
	silent := false
	return func(tag, command string) string {
		silent = silent || strings.HasPrefix(command, silentAt)
		switch {
		case silent:
			return ""
		case strings.HasPrefix(command, "CAPABILITY"):
			return "* CAPABILITY " + caps + "\r\n" + tag + " OK done\r\n"
		}
		// No capabilities beside the answer, so that the client asks.
		return tag + " OK done\r\n"
	}
}

func TestAServerSilentAfterTheLoginHoldsTheCallNoLongerThanItsContext(t *testing.T) {
	const caps = "IMAP4rev1 ENABLE UTF8=ACCEPT"
	for _, at := range []string{"CAPABILITY", "ENABLE"} {
		for _, ends := range []struct {
			name string
			with func(context.Context) (context.Context, context.CancelFunc)
			want error
		}{
			{"past its deadline", func(ctx context.Context) (context.Context, context.CancelFunc) {
				return context.WithTimeout(ctx, 300*time.Millisecond)
			}, context.DeadlineExceeded},
			{"cancelled", func(ctx context.Context) (context.Context, context.CancelFunc) {
				ctx, cancel := context.WithCancel(ctx)
				time.AfterFunc(300*time.Millisecond, cancel)
				return ctx, cancel
			}, context.Canceled},
		} {
			t.Run(at+" "+ends.name, func(t *testing.T) {
				srv := providertest.NewScriptedIMAP(t, "* OK [CAPABILITY IMAP4rev1] scripted", signsInThenSilent(caps, at))
				mb := scriptedMailbox(t, provider.KindIMAP, srv)
				ctx, cancel := ends.with(t.Context())
				defer cancel()

				began := time.Now()
				done := make(chan error, 1)
				go func() {
					sess, err := mb.Open(ctx, provider.RoleInteractive)
					if sess != nil {
						_ = sess.Close()
					}
					done <- err
				}()
				var err error
				select {
				case err = <-done:
				case <-time.After(10 * time.Second):
					t.Fatal("the call outlived its context")
				}
				// As the login's own timeout is: a connection that closed,
				// for the context's reason.
				if !errors.Is(err, ends.want) || !errors.Is(err, provider.ErrConnClosed) {
					t.Errorf("after %v: %v, want ErrConnClosed for %v", time.Since(began), err, ends.want)
				}
				if commands := srv.Commands(); !strings.HasPrefix(commands[len(commands)-1], at) {
					t.Errorf("the server went silent at %q, want %s", commands, at)
				}
				srv.WaitClosed(t)
				noClientLeft(t)
			})
		}
	}
}

// noClientLeft fails the test unless every goroutine of an IMAP client ends
// within a few seconds, but for one that waits for a server to go ahead with
// a login it has refused: nothing can wake that one.
func noClientLeft(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		buf := make([]byte, 1<<20)
		left := ""
		for stack := range strings.SplitSeq(string(buf[:runtime.Stack(buf, true)]), "\n\n") {
			if strings.Contains(stack, "imapclient.") && !strings.Contains(stack, "(*ContinuationRequest).Wait") {
				left += stack + "\n\n"
			}
		}
		if left == "" {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("an IMAP client is still running:\n%s", left)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestALoginRefusedBetweenItsPartsHoldsTheCallNoLongerThanItsContext(t *testing.T) {
	// A name and a password that are not ASCII go one after the other, each
	// once the server says to go ahead. This server does so and refuses the
	// login at once, so the client waits for a second word that never comes.
	srv := providertest.NewScriptedIMAP(t, scriptedGreeting, func(tag, command string) string {
		if strings.HasPrefix(command, "LOGIN") {
			return "+ go\r\n" + tag + " NO sorry\r\n"
		}
		return ""
	})
	mb := scriptedMailboxWith(t, provider.Config{
		Kind: provider.KindIMAP, IMAPAddr: srv.Addr,
		Credentials: provider.Credentials{User: "béa", Password: "senhaçã"},
	})
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := mb.Open(ctx, provider.RoleInteractive)
		done <- err
	}()
	select {
	case err := <-done:
		// Refused, when the client had already asked for the second word by
		// the time the refusal came; a connection that closed otherwise.
		if err == nil || (!errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, provider.ErrAuthFailed)) {
			t.Errorf("the login ended as %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the call outlived its context")
	}
	srv.WaitClosed(t)
	noClientLeft(t)
}

func TestAServerThatWillNotListItsCapabilitiesIsOneWithNone(t *testing.T) {
	srv := providertest.NewScriptedIMAP(t, "* OK scripted", func(tag, command string) string {
		if strings.HasPrefix(command, "CAPABILITY") {
			return tag + " BAD not here\r\n"
		}
		return tag + " OK done\r\n"
	})
	sess, err := scriptedMailbox(t, provider.KindIMAP, srv).Open(t.Context(), provider.RoleSync)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if caps := sess.Caps(); caps.UIDPlus || caps.Move || caps.Idle {
		t.Errorf("it is said to have %+v", caps)
	}
	_ = sess.Close()
	srv.WaitClosed(t)
}

func TestASignInRefusedBecauseIMAPIsOffIsNoRefusedCredential(t *testing.T) {
	for _, c := range []struct {
		name, reply string
		off         bool
	}{
		{"off for the account", "NO [ALERT] Your account is not enabled for IMAP use. Please visit your settings page " +
			"and enable your account for IMAP access. (Failure)", true},
		{"off for the domain", "NO [ALERT] IMAP access is disabled for your domain. Please contact your domain " +
			"administrator for questions about this feature. (Failure)", true},
		{"with the code of a refused credential", "NO [AUTHENTICATIONFAILED] IMAP is disabled for this mailbox", true},
		{"in a BAD, which is about the command", "BAD IMAP is disabled", false},
		{"for now", "NO [UNAVAILABLE] IMAP is disabled during maintenance, try again later", false},
		{"a refused credential", "NO [AUTHENTICATIONFAILED] Invalid credentials (Failure)", false},
		{"one or the other", "NO [AUTHENTICATIONFAILED] LOGIN invalid credentials or IMAP is disabled, please verify " +
			"your email settings", false},
		{"a setting that is on", "NO Invalid credentials. IMAP is enabled for this account", false},
	} {
		for _, kind := range []provider.Kind{provider.KindGmail, provider.KindMicrosoft, provider.KindIMAP} {
			t.Run(c.name+" "+string(kind), func(t *testing.T) {
				srv := providertest.NewScriptedIMAP(t, "* OK [CAPABILITY IMAP4rev1 AUTH=XOAUTH2 SASL-IR] scripted",
					func(tag, _ string) string { return tag + " " + c.reply + "\r\n" })
				_, err := scriptedMailbox(t, kind, srv).Open(t.Context(), provider.RoleSync)
				if got := errors.Is(err, provider.ErrNotConnected); got != c.off {
					t.Fatalf("%q is %v (class %s); IMAP off: %v, want %v", c.reply, err, provider.Class(err), got, c.off)
				}
				if c.off && (errors.Is(err, provider.ErrAuthFailed) || errors.Is(err, provider.ErrNeedsReauth)) {
					t.Errorf("%v also refuses the credential", err)
				}
				if refused := errors.Is(err, provider.ErrAuthFailed) || errors.Is(err, provider.ErrNeedsReauth); c.name == "one or the other" && !refused {
					t.Errorf("%q is %v, want a refused credential", c.reply, err)
				}
				if c.off && len(srv.Commands()) != 1 {
					t.Errorf("a credential the server did not refuse was sent again: %d commands", len(srv.Commands()))
				}
			})
		}
	}
}

func TestATaggedNOToAPasswordLoginRefusesThePasswordUnlessItSaysWhatElseIsWrong(t *testing.T) {
	// Whoever counts wrong passwords counts these: read as a missing folder,
	// a session that ended or a server that asks for time, a wrong password
	// would cost nothing, and a person would be told that the server was not
	// reached.
	for _, c := range []struct {
		reply string
		want  error // what it is; ErrAuthFailed is a refused password
	}{
		{"NO LOGIN failed.", provider.ErrAuthFailed},
		{"NO sorry", provider.ErrAuthFailed},
		{"NO Login incorrect, please try again", provider.ErrAuthFailed},
		{"NO Invalid user name or password. Please try again.", provider.ErrAuthFailed},
		{"NO [AUTHORIZATIONFAILED] wrong password, try again", provider.ErrAuthFailed},
		{"NO Mailbox does not exist", provider.ErrAuthFailed},
		{"NO [NONEXISTENT] no such mailbox", provider.ErrAuthFailed},
		{"NO session expired", provider.ErrAuthFailed},
		{"NO connection closed by policy", provider.ErrAuthFailed},
		{"NO [UNAVAILABLE] Temporary authentication failure.", provider.ErrTemporary},
		{"NO [UNAVAILABLE] cannot check that password now, try again", provider.ErrTemporary},
		{"NO [INUSE] another client holds the mailbox", provider.ErrTemporary},
		{"NO [SERVERBUG] LOGIN Server error - Please try again later", provider.ErrTemporary},
		{"NO Password checks are temporarily off", provider.ErrTemporary},
		{"NO Server Unavailable. 15", provider.ErrTemporary},
		{"NO [LIMIT] LOGIN Rate limit hit, wrong password", provider.ErrRateLimited},
		{"NO [ALERT] Too many simultaneous connections. (Failure)", provider.ErrTooManyConnections},
		{"NO User is authenticated but not connected.", provider.ErrNotConnected},
		{"NO IMAP access is disabled for your domain", provider.ErrNotConnected},
	} {
		t.Run(c.reply, func(t *testing.T) {
			srv := providertest.NewScriptedIMAP(t, scriptedGreeting, func(tag, _ string) string { return tag + " " + c.reply + "\r\n" })
			_, err := scriptedMailbox(t, provider.KindIMAP, srv).Open(t.Context(), provider.RoleSync)
			if !errors.Is(err, c.want) {
				t.Errorf("it is %v (class %s), want %v", err, provider.Class(err), c.want)
			}
			if got := errors.Is(err, provider.ErrAuthFailed); got != errors.Is(c.want, provider.ErrAuthFailed) {
				t.Errorf("it is %v (class %s); a refused password: %v", err, provider.Class(err), got)
			}
			if errors.Is(err, provider.ErrLoginUnanswered) {
				t.Errorf("%v is said to have been left unanswered", err)
			}
		})
	}
}

func TestIMAPSaidToBeOffOutsideTheSignInIsNoSignInsRefusal(t *testing.T) {
	// The same words may be a folder's name.
	srv := providertest.NewScriptedIMAP(t, scriptedGreeting, func(tag, command string) string {
		if strings.HasPrefix(command, "SELECT") || strings.HasPrefix(command, "EXAMINE") {
			return tag + " NO no such folder: IMAP is disabled\r\n"
		}
		return tag + " OK done\r\n"
	})
	sess, err := scriptedMailbox(t, provider.KindIMAP, srv).Open(t.Context(), provider.RoleSync)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sess.Close() }()
	_, err = sess.Select(t.Context(), "IMAP is disabled", true, 0)
	if err == nil || errors.Is(err, provider.ErrNotConnected) {
		t.Errorf("a folder's refusal is %v", err)
	}
}
