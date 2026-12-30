package imap

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"syscall"
	"testing"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"

	"github.com/thehappieco/mailie/internal/netguard"
	"github.com/thehappieco/mailie/internal/provider"
)

// An answer that came whole and cannot be read may cost its message, which is
// left out for good. So it is told from an answer that was cut short wherever
// that was cut, whatever cut it, and from every other failure there is.

// references is the literal every summary is fetched with.
const references = "References: <a@mail.example>\r\n <b@mail.example>\r\n\r\n"

// twoSummaries is a server's whole answer to a FETCH of summaries, but for the
// tag: a message of one part, and one of three with a name in a literal.
var twoSummaries = "* 1 FETCH (UID 7 FLAGS (\\Seen $Label1) INTERNALDATE \"21-Sep-2026 10:15:00 -0300\" RFC822.SIZE 4321 " +
	`ENVELOPE ("Mon, 21 Sep 2026 10:15:00 -0300" "Fatura \"9\"" (("Ana" NIL "ana" "mail.example")) NIL NIL ` +
	`((NIL NIL "person" "mail.example")) NIL NIL "<a@mail.example>" "<fatura-09@mail.example>") ` +
	`BODYSTRUCTURE ("TEXT" "PLAIN" ("CHARSET" "utf-8") NIL NIL "7BIT" 24 1 NIL NIL NIL NIL) ` +
	fmt.Sprintf("BODY[HEADER.FIELDS (REFERENCES)] {%d}\r\n%s)\r\n", len(references), references) +
	`* 2 FETCH (UID 8 FLAGS () INTERNALDATE "21-Sep-2026 11:15:00 +0000" RFC822.SIZE 91234 ` +
	`ENVELOPE ("Mon, 21 Sep 2026 11:15:00 +0000" {5}` + "\r\nPhoto" + ` NIL NIL NIL NIL NIL NIL NIL "<8@mail.example>") ` +
	`BODYSTRUCTURE ((("TEXT" "PLAIN" ("CHARSET" "utf-8") NIL NIL "7BIT" 24 1 NIL NIL NIL NIL)` +
	`("TEXT" "HTML" ("CHARSET" "utf-8") NIL NIL "QUOTED-PRINTABLE" 240 9 NIL NIL NIL NIL) "ALTERNATIVE" ("BOUNDARY" "x") NIL NIL NIL)` +
	`("IMAGE" "JPEG" ("NAME" "photo.jpg") NIL NIL "BASE64" 90000 NIL ("ATTACHMENT" ("FILENAME" "photo.jpg")) NIL NIL) ` +
	`"MIXED" ("BOUNDARY" "y") NIL NIL NIL) ` +
	"BODY[HEADER.FIELDS (REFERENCES)] {2}\r\n\r\n)\r\n"

// endsWith is a connection whose far end closing reads as err.
type endsWith struct {
	net.Conn
	err error
}

func (c endsWith) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if errors.Is(err, io.EOF) {
		err = c.err
	}
	return n, err
}

// summariesOver fetches two summaries from a server that says answer, whole or
// not, and nothing more: its end of the connection then closes, which the
// client reads as ended. It returns what the FETCH and what the connection
// failed with, and how many messages came first.
func summariesOver(t *testing.T, answer string, ended error, password bool) (fetched int, err, cause error) {
	t.Helper()
	near, far := net.Pipe()
	defer func() { _ = far.Close() }()
	go func() {
		defer func() { _ = far.Close() }()
		if _, err := io.WriteString(far, "* OK [CAPABILITY IMAP4rev1] scripted\r\n"); err != nil {
			return
		}
		buf := make([]byte, 1024)
		n, err := far.Read(buf)
		if err != nil {
			return
		}
		tag, _, _ := strings.Cut(string(buf[:n]), " ")
		_, _ = io.WriteString(far, strings.ReplaceAll(answer, "TAG", tag))
	}()
	client := imapclient.New(endsWith{near, ended}, nil)
	defer func() { _ = client.Close() }()
	sess := &session{
		client: client, role: provider.RoleSync, spool: t.TempDir(), password: password,
		events: make(chan provider.IdleEvent, idleEventBuffer),
	}
	err = sess.FetchSummaries(t.Context(), imap.UIDSetNum(7, 8), 0, func(provider.Summary) error {
		fetched++
		return nil
	})
	closedWithin(t, sess)
	return fetched, err, sess.CloseCause()
}

func read(err error) error {
	return &net.OpError{Op: "read", Net: "tcp", Addr: &net.TCPAddr{IP: net.IPv4(192, 0, 2, 1), Port: 993}, Err: err}
}

func TestAnAnswerCutInTheMiddleIsNotAnUnreadableMessage(t *testing.T) {
	const whole = "TAG OK FETCH completed\r\n"
	answer := twoSummaries + whole
	if n, err, _ := summariesOver(t, answer, io.EOF, false); n != 2 || err != nil {
		t.Fatalf("the whole answer gave %d messages and %v", n, err)
	}
	for _, end := range []struct {
		name string
		err  error
		// outage is an end the server had no part in.
		outage bool
	}{
		{"hung up", io.EOF, false},
		{"reset", read(os.NewSyscallError("read", syscall.ECONNRESET)), false},
		{"timed out", read(os.ErrDeadlineExceeded), true},
		{"lost", read(os.NewSyscallError("read", syscall.ETIMEDOUT)), true},
		{"unreachable", read(os.NewSyscallError("read", syscall.EHOSTUNREACH)), true},
		{"the network gone", read(os.NewSyscallError("read", syscall.ENETDOWN)), true},
		{"aborted", read(os.NewSyscallError("read", syscall.ECONNABORTED)), true},
		{"closed on this side", read(net.ErrClosed), false},
		{"a closed pipe", read(io.ErrClosedPipe), false},
		{"broken in TLS", &net.OpError{Op: "local error", Err: errors.New("tls: bad record MAC")}, true},
	} {
		t.Run(end.name, func(t *testing.T) {
			for at := range answer {
				if end.err != io.EOF && at%3 != 0 { //nolint:errorlint // the value the case above holds
					continue
				}
				password := at%2 == 0
				n, err, cause := summariesOver(t, answer[:at], end.err, password)
				if err == nil && n == 2 && strings.Contains(answer[:at], "TAG OK") {
					// Every message, and the server's word that they are all:
					// what is cut is the rest of a line nobody reads.
					err = cause
				}
				for what, got := range map[string]error{"the FETCH": err, "the connection": cause} {
					if !errors.Is(got, provider.ErrConnClosed) || errors.Is(got, provider.ErrUnreadable) {
						t.Fatalf("cut after %q (password %v): %s failed with %q (class %s), want a connection that closed",
							tail(answer[:at]), password, what, got, provider.Class(got))
					}
				}
				if errors.Is(err, provider.ErrServerEnded) && end.outage {
					t.Fatalf("cut after %q: %q is said to be the server ending the connection", tail(answer[:at]), err)
				}
			}
		})
	}
}

func tail(s string) string { return s[max(0, len(s)-24):] }

func TestAnAnswerThatCameWholeAndCannotBeReadIsAnUnreadableMessage(t *testing.T) {
	for name, broken := range map[string][2]string{
		"an unclosed list in a body structure":   {`("BOUNDARY" "x") NIL NIL NIL)`, `("BOUNDARY" "x" NIL NIL NIL)`},
		"a body structure with a word for lines": {`"QUOTED-PRINTABLE" 240 9`, `"QUOTED-PRINTABLE" 240 nine`},
		"a body structure with a list for size":  {`"BASE64" 90000`, `"BASE64" (90000)`},
		"a body structure that is no list":       {`BODYSTRUCTURE ("TEXT"`, `BODYSTRUCTURE "TEXT"`},
		"a subject that never ends":              {`"Fatura \"9\""`, `"Fatura \"9`},
		"an envelope one field short":            {`NIL NIL "<a@mail.example>"`, `NIL "<a@mail.example>"`},
		"an address that is no list":             {`((NIL NIL "person" "mail.example"))`, `"person@mail.example"`},
		"a date that is none":                    {`21-Sep-2026 10:15:00 -0300" RFC822`, `yesterday" RFC822`},
		"a literal longer than it says":          {"{2}\r\n\r\n)", "{2}\r\n\r\nmore)"},
		"an item nobody asked for":               {"UID 8 FLAGS ()", "UID 8 X-WHAT () FLAGS ()"},
		"a word after the end of an answer":      {"{2}\r\n\r\n)", "{2}\r\n\r\n)more"},
	} {
		t.Run(name, func(t *testing.T) {
			for _, password := range []bool{false, true} {
				if strings.Count(twoSummaries, broken[0]) != 1 {
					t.Fatalf("%q is in the answer %d times", broken[0], strings.Count(twoSummaries, broken[0]))
				}
				answer := strings.Replace(twoSummaries, broken[0], broken[1], 1) + "TAG OK FETCH completed\r\n"
				_, err, cause := summariesOver(t, answer, io.EOF, password)
				for what, got := range map[string]error{"the FETCH": err, "the connection": cause} {
					if !errors.Is(got, provider.ErrUnreadable) || !errors.Is(got, provider.ErrConnClosed) ||
						errors.Is(got, provider.ErrServerEnded) {
						t.Errorf("%s failed with %q (class %s), want an answer that cannot be read", what, got, provider.Class(got))
					}
					if class := provider.Class(got); class != "connection_closed" {
						t.Errorf("class = %q", class)
					}
				}
			}
		})
	}
}

func TestALineThatDescribesNoMessageLeavesNoneOut(t *testing.T) {
	// A server that fails says so in whatever words are at hand, or something
	// between it and this client does, in the place of an answer or between
	// two. The messages asked for are not to blame, and one of them alone would
	// be left out after two of these, a second apart.
	first, _, _ := strings.Cut(twoSummaries, "* 2 FETCH")
	for _, said := range []string{
		"Internal error", "PHP Warning: what is this", "BYE too busy", "*BYE too busy", "-ERR too busy",
		"HTTP/1.1 503 Service Unavailable\r\n", "<html>", "(busy)", "", "TAG", "other OK FETCH completed",
		"* BYE [] too busy", "* BYE [(] too busy",
	} {
		for _, before := range []string{"", first} {
			_, err, cause := summariesOver(t, before+said+"\r\n", io.EOF, false)
			for what, got := range map[string]error{"the FETCH": err, "the connection": cause} {
				if !errors.Is(got, provider.ErrConnClosed) || errors.Is(got, provider.ErrUnreadable) {
					t.Errorf("%q: %s failed with %q (class %s), want a connection that closed", said, what, got, provider.Class(got))
				}
			}
		}
	}
}

func TestAnAnswerBrokenAnywhereIsReadOrUnreadableAndNothingElse(t *testing.T) {
	// One byte changed at each place in turn, the answer whole: what comes of
	// it is a message read, an answer nobody can read, or a client still
	// waiting for the rest of a longer literal when the server hangs up. Never
	// a command that merely failed, which would be tried again for ever.
	const whole = "TAG OK FETCH completed\r\n"
	unreadable := 0
	for at := range twoSummaries {
		for _, with := range []byte{0, ')', '"'} {
			answer := []byte(twoSummaries + whole)
			answer[at] = with
			_, err, _ := summariesOver(t, string(answer), io.EOF, at%2 == 0)
			switch {
			case err == nil:
			case errors.Is(err, provider.ErrUnreadable):
				unreadable++
			case !errors.Is(err, provider.ErrConnClosed):
				t.Errorf("%q instead of %q after %q: %q (class %s)", with, twoSummaries[at], tail(twoSummaries[:at]), err, provider.Class(err))
			}
		}
	}
	if unreadable < len(twoSummaries) {
		t.Errorf("%d of %d broken answers are unreadable", unreadable, 3*len(twoSummaries))
	}
}

func TestNoOrdinaryFailureIsAnUnreadableMessage(t *testing.T) {
	no := func(text string) error { return &imap.Error{Type: imap.StatusResponseTypeNo, Text: text} }
	bad := func(text string) error { return &imap.Error{Type: imap.StatusResponseTypeBad, Text: text} }
	for _, err := range []error{
		io.EOF, io.ErrUnexpectedEOF, net.ErrClosed, context.Canceled, context.DeadlineExceeded, os.ErrDeadlineExceeded,
		read(syscall.ECONNRESET), read(os.ErrDeadlineExceeded), read(net.ErrClosed),
		&net.OpError{Op: "dial", Net: "tcp", Err: syscall.ECONNREFUSED},
		&net.OpError{Op: "dial", Net: "tcp", Err: netguard.ErrPrivateAddress},
		&net.DNSError{Err: "no such host", Name: "mail.example"},
		&imap.Error{Type: imap.StatusResponseTypeBye, Text: "Session expired, please login again."},
		&imap.Error{Type: imap.StatusResponseTypeBye, Text: "in response to nothing"},
		no("in response to your FETCH: some messages could not be read"), no("Some of the requested messages no longer exist."),
		no("[SERVERBUG] Internal error occurred. Refer to server log for more information."),
		no("AUTHENTICATE failed."), no("[AUTHENTICATIONFAILED] Invalid credentials (Failure)"), no("Server Unavailable. 15"),
		no("Too many simultaneous connections. (Failure)"), no("[OVERQUOTA] Quota exceeded"), no(""),
		no("Account exceeded command or bandwidth limits. (Failure)"),
		no("Request is throttled. Suggested Backoff Time: 299961 milliseconds"),
		bad("User is authenticated but not connected."), bad("Command Argument Error. 11"), bad("Unknown command"),
		errors.New("in continue-req: imapwire: expected CRLF, got \"x\""),
		errors.New("in resp-text: imapwire: expected ']', got \" \""),
		errors.New("got error before greeting: in response: cannot read tag: imapwire: expected '*' or atom"),
		// A type of response nobody taught this client, which any message's
		// answer may come beside.
		errors.New(`in response-data: unsupported response type "VANISHED"`),
		// A body whose end was never read, whatever ended it.
		errors.New("in response: imapwire: cannot decode while a literal is open"),
		errors.New("in response: cannot read tag: read tcp 192.0.2.1:993: read: connection timed out"),
		// Each word by itself, for a connection that says less than a socket.
		errors.New("in response-data: in msg-att: i/o timeout"), errors.New("in response-data: connection timed out"),
		errors.New("in response-data: use of closed network connection"), errors.New("in response: io: read/write on closed pipe"),
		errors.New("in response: broken pipe"), errors.New("in response-data: tls: use of a broken record"),
		errors.New("imapclient: panic reading response: read tcp 192.0.2.1:993: use of closed network connection\ngoroutine 1"),
	} {
		for _, got := range []error{classify(err, nil), withoutReply(classify(err, nil)), classifyAuth(err, nil, provider.AuthFailureTagged), unanswered(err)} {
			if got == nil || errors.Is(got, provider.ErrUnreadable) {
				t.Errorf("%q is read as %v", err, got)
			}
		}
	}
	// The stack below a panic says anything, and none of it counts.
	panicked := errors.New("imapclient: panic reading response: runtime error: index out of range [3] with length 3\n" +
		"goroutine 7: net.(*conn).Read ... i/o timeout ... unexpected EOF ... 535 ... login failed")
	if got := classify(panicked, nil); !errors.Is(got, provider.ErrUnreadable) {
		t.Errorf("a panic over an answer is %v (class %s)", got, provider.Class(got))
	}
}

func TestAnAnswerCutDuringALoginRefusesNoCredential(t *testing.T) {
	// Exchange refuses a token with a bare NO, so a login that failed for no
	// reason this client knows is read as one: a cut answer is a reason.
	for _, text := range []string{
		"in resp-text: unexpected EOF",
		"in resp-text-code: unexpected EOF",
		"in capability-data: unexpected EOF",
		"in response: cannot read type: read tcp 192.0.2.1:993: read: connection reset by peer",
		"in continue-req: imapwire: expected CRLF: unexpected EOF",
	} {
		got := classifyAuth(errors.New(text), nil, provider.AuthFailureTagged)
		if !errors.Is(got, provider.ErrServerEnded) || errors.Is(got, provider.ErrAuthFailed) {
			t.Errorf("%q = %v (class %s), want the server ending the connection", text, got, provider.Class(got))
		}
	}
}
