package imap

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"reflect"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"

	"github.com/thehappieco/mailie/internal/provider"
)

// replies is a connection whose server answers each command that comes with the
// next of answers, with that command's tag wherever it says <tag>, and hangs up
// when it has none left.
type replies struct {
	net.Conn
	answers []string
	asked   chan string
	closed  chan struct{}
	once    sync.Once
	left    *strings.Reader
}

func newReplies(answers ...string) *replies {
	return &replies{
		answers: answers, asked: make(chan string, 64), closed: make(chan struct{}),
		left: strings.NewReader("* OK [CAPABILITY IMAP4rev1] ready\r\n"),
	}
}

func (r *replies) Read(p []byte) (int, error) {
	for r.left.Len() == 0 {
		if len(r.answers) == 0 {
			return 0, io.EOF
		}
		select {
		case command := <-r.asked:
			tag, _, _ := strings.Cut(command, " ")
			r.left, r.answers = strings.NewReader(strings.ReplaceAll(r.answers[0], "<tag>", tag)), r.answers[1:]
		case <-r.closed:
			return 0, net.ErrClosed
		}
	}
	return r.left.Read(p)
}

func (r *replies) Write(p []byte) (int, error) {
	select {
	case <-r.closed:
		return 0, net.ErrClosed
	default:
	}
	select {
	case r.asked <- string(p):
	default:
	}
	return len(p), nil
}

func (r *replies) Close() error {
	r.once.Do(func() { close(r.closed) })
	return nil
}

func (r *replies) SetReadDeadline(time.Time) error  { return nil }
func (r *replies) SetWriteDeadline(time.Time) error { return nil }

// readings are the commands whose answers both readers are given: each returns
// all that go-imap makes of one. w is nil where go-imap reads alone.
var readings = []func(c *imapclient.Client, w *wire) (any, error){
	func(c *imapclient.Client, _ *wire) (any, error) {
		var got []*imapclient.FetchMessageBuffer
		cmd := c.Fetch(imap.UIDSetNum(7, 8), &imap.FetchOptions{
			UID: true, Flags: true, InternalDate: true, RFC822Size: true, ModSeq: true, Envelope: true,
			BodyStructure: &imap.FetchItemBodyStructure{Extended: true},
			BodySection:   []*imap.FetchItemBodySection{referencesSection},
		})
		for msg := cmd.Next(); msg != nil; msg = cmd.Next() {
			buf := collect(msg)
			withoutAttached(buf.BodyStructure)
			got = append(got, buf)
		}
		return got, cmd.Close()
	},
	func(c *imapclient.Client, _ *wire) (any, error) {
		folders, err := c.List("", "*", nil).Collect()
		var got []imap.ListData
		for _, f := range folders {
			got = append(got, imap.ListData{Attrs: f.Attrs, Delim: f.Delim, Mailbox: f.Mailbox})
		}
		return got, err
	},
	func(c *imapclient.Client, w *wire) (any, error) {
		data, err := c.UIDSearch(&imap.SearchCriteria{}, &imap.SearchOptions{ReturnAll: true, ReturnCount: true}).Wait()
		if err != nil {
			return nil, err
		}
		if w == nil {
			return fmt.Sprint(data.AllUIDs(), data.Count), nil
		}
		found := w.result()
		return fmt.Sprint(found.uids(), found.count), nil
	},
	func(c *imapclient.Client, _ *wire) (any, error) {
		return c.Select("INBOX", nil).Wait()
	},
	func(c *imapclient.Client, _ *wire) (any, error) {
		data, err := c.Status("INBOX", &imap.StatusOptions{NumMessages: true}).Wait()
		if err != nil {
			return nil, err
		}
		return statusFromData(data), nil
	},
	func(c *imapclient.Client, _ *wire) (any, error) {
		return c.Copy(imap.UIDSetNum(7, 8), "Archive").Wait()
	},
}

// withoutAttached leaves out what a wire does not hand on: what a server says of
// a message inside another (wire.attached).
func withoutAttached(bs imap.BodyStructure) {
	switch bs := bs.(type) {
	case *imap.BodyStructureMultiPart:
		for _, part := range bs.Children {
			withoutAttached(part)
		}
	case *imap.BodyStructureSinglePart:
		if bs.MessageRFC822 != nil {
			bs.MessageRFC822.Envelope, bs.MessageRFC822.BodyStructure = nil, nil
		}
	}
}

// readThrough is what go-imap reads of an answer, behind a wire or alone, and what the
// wire refused of it.
func readThrough(which byte, answer string, wired bool) (got any, err, refused error) {
	conn := newReplies(answer)
	defer func() { _ = conn.Close() }()
	var w *wire
	var over net.Conn = conn
	heard := make(chan error, 1)
	if wired {
		w = newWire(conn, "", func(err error) { heard <- err })
		over = w
	}
	type result struct {
		got any
		err error
	}
	done := make(chan result, 1)
	go func() {
		client := imapclient.New(over, nil)
		if err := client.WaitGreeting(); err != nil {
			done <- result{err: err}
			return
		}
		got, err := readings[int(which)%len(readings)](client, w)
		if !wired && err == nil {
			// It says that a command is over before the line is.
			<-client.Closed()
			err = client.Close()
		}
		done <- result{got, err}
	}()
	select {
	case r := <-done:
		got, err = r.got, r.err
	case <-time.After(2 * time.Second):
		err = errStuck
	}
	select {
	case refused = <-heard:
	default:
	}
	return got, err, refused
}

var errStuck = errors.New("nothing came of it")

// FuzzTheWireReadsAsTheLibraryDoes holds the two readers of one connection
// together: whatever go-imap reads of an answer by itself it reads the same
// behind a wire, and what a wire cannot follow go-imap cannot either. Only
// what the wire refuses on purpose, in words of its own, may differ.
func FuzzTheWireReadsAsTheLibraryDoes(f *testing.F) {
	const ok = "<tag> OK done\r\n"
	for which, answer := range []string{
		twoSummaries + ok,
		"* LIST (\\HasNoChildren \\Sent) \"/\" \"Sent &AOk-\"\r\n* LIST () NIL {3}\r\na\"b (CHILDINFO (\"SUBSCRIBED\"))\r\n" + ok,
		"* ESEARCH (TAG \"<tag>\") UID COUNT 4 ALL 1,7:9 MODSEQ 7\r\n" + ok,
		"* 3 EXISTS\r\n* 0 RECENT\r\n* FLAGS (\\Seen $a)\r\n* OK [PERMANENTFLAGS (\\Seen \\*)] ok\r\n* OK [UIDVALIDITY 4]\r\n* OK [UIDNEXT 9] n\r\n* OK [HIGHESTMODSEQ 7] h\r\n" + ok,
		"* STATUS INBOX (MESSAGES 3 UIDNEXT 9 SIZE 12 APPENDLIMIT NIL)\r\n" + ok,
		"<tag> OK [COPYUID 3 7:8 11,12] done\r\n",
	} {
		f.Add(byte(which), answer)
	}
	f.Add(byte(2), "* SEARCH 9 8 7 3 (MODSEQ 4)\r\n* SEARCH\r\n"+ok)
	f.Add(byte(0), "* 1 FETCH (UID 7 BODYSTRUCTURE (\"MESSAGE\" \"RFC822\" NIL NIL NIL \"7BIT\" -1 (NIL NIL NIL NIL NIL NIL NIL NIL NIL NIL) (\"text\" \"plain\" NIL NIL NIL NIL 3 1) 4 NIL NIL (\"en\" {2}\r\npt) \"x\" (1 (2) \"3\") a))\r\n"+ok)
	f.Add(byte(0), "* 1 FETCH (UID 7 BODYSTRUCTURE ((\"message\" \"global\" NIL NIL NIL \"7bit\" 30 NIL (\"inline\" (\"a\" \"b\" \"c\" \"d\")) NIL NIL)(\"text\" \"plain\" (\"\" \"x\" \"charset\" \"a\") NIL NIL \"7bit\" 3 1) \"mixed\"))\r\n"+ok)
	f.Add(byte(1), "* LIST () \"/\" \"R&D\"\r\n* LIST () \"/\" \"a&2D3eAA-&-&AOkA6Q-,\"\r\n* LIST () \"/\" caf\xe9\r\n"+ok)
	f.Add(byte(0), "* 9 FETCH (FLAGS ( a) UID 8 RFC822.SIZE 3 BODY[] {3}\r\nabc BODY[HEADER.FIELDS (\"References\")]<0> \"a\\\"\" MODSEQ (7) BODY (\"a\" \"b\" (\"c\" \"d\") NIL NIL NIL 3))\r\n"+ok)
	f.Fuzz(func(t *testing.T, which byte, answer string) {
		// Longer ones are what the bounds are for, and what a server can do is
		// read by a rule of the wire's own (names, enabling).
		if upper := strings.ToUpper(answer); len(answer) > 4096 || strings.Contains(upper, "CAPABILITY") || strings.Contains(upper, "ENABLED") {
			t.Skip()
		}
		behind, err, refused := readThrough(which, answer, true)
		if errors.Is(err, errStuck) {
			t.Fatalf("nothing came of %q", answer)
		}
		if refused != nil && (!strings.Contains(refused.Error(), "cannot") || brokenLiteral.MatchString(answer)) {
			return // on purpose
		}
		alone, aloneErr, _ := readThrough(which, answer, false)
		if aloneErr != nil || emptyName.MatchString(answer) {
			return
		}
		if err != nil {
			t.Fatalf("%q\nis read by the library alone, as %s, and behind the wire fails with %v (%v)", answer, shown(alone), err, refused)
		}
		if !reflect.DeepEqual(alone, behind) {
			t.Fatalf("%q\nis %s\nto the library alone, and behind the wire\n   %s", answer, shown(alone), shown(behind))
		}
	})
}

// emptyName is what a parameter without a name has for one, where go-imap takes
// its value for the name of the next (wire.params).
var emptyName = regexp.MustCompile(`""|\{0+\}`)

// brokenLiteral is a literal with no length, which go-imap takes for whatever
// comes after its brace.
var brokenLiteral = regexp.MustCompile(`\{(\D|$)|\{\d+([^\d}]|$)|\{\d+\} ?[^\r\n ]`)

func shown(v any) string {
	if msgs, ok := v.([]*imapclient.FetchMessageBuffer); ok {
		var out strings.Builder
		for _, m := range msgs {
			fmt.Fprintf(&out, "%+v %+v %+v; ", *m, m.Envelope, m.BodyStructure)
		}
		return out.String()
	}
	return fmt.Sprintf("%+v", v)
}

// FuzzASessionComesBackWhateverItsServerSays gives a server's every word to a
// session in use. Each thing asked of it has to end, soon, with nothing of the
// process gone and little of its memory.
func FuzzASessionComesBackWhateverItsServerSays(f *testing.F) {
	const next, ok = "\x00", "<tag> OK done\r\n"
	f.Add("* LIST () \"/\" INBOX\r\n" + ok + next + "* 9 EXISTS\r\n* OK [UIDVALIDITY 3] v\r\n" + ok + next + "* SEARCH 7 8\r\n" + ok + next +
		twoSummaries + ok + next + "* 7 FETCH (UID 7 FLAGS (\\Seen) MODSEQ (4))\r\n" + ok + next + "* OK [COPYUID 3 7 9] m\r\n* 7 EXPUNGE\r\n" + ok + next +
		"* 8 FETCH (UID 8 BODY[] {3}\r\nabc)\r\n" + ok + next + "+ idling\r\n* 10 EXISTS\r\n* 9 FETCH (FLAGS () BODY[] {2}\r\nab)\r\n" + next + ok)
	f.Add("* ESEARCH (TAG \"<tag>\") UID ALL 1:9\r\n" + ok)
	f.Add(ok + next + "* ENABLED UTF8=ACCEPT\r\n* OK [CAPABILITY MOVE] x\r\n* 0 EXPUNGE\r\n" + ok + next + "* BYE\r\n")
	f.Fuzz(func(t *testing.T, said string) {
		if len(said) > 64<<10 {
			t.Skip()
		}
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		started := time.Now()

		sess := &session{
			role: provider.RoleIdle, spool: t.TempDir(), events: make(chan provider.IdleEvent, idleEventBuffer),
			caps: provider.Caps{Move: true, UIDPlus: true, Idle: true, ESearch: true, CondStore: true},
			log:  slog.New(slog.DiscardHandler),
		}
		sess.connect(newReplies(strings.Split(said, next)...), &imapclient.Options{UnilateralDataHandler: sess.unilateralHandler()})
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()
		set := imap.UIDSetNum(7, 8)
		_, _ = sess.ListFolders(ctx, false)
		_, _ = sess.Select(ctx, "INBOX", true, 0)
		_, _ = sess.UIDs(ctx, set, time.Time{})
		_ = sess.FetchSummaries(ctx, set, 0, func(provider.Summary) error { return nil })
		_, _ = sess.FetchFlags(ctx, set, 0)
		_ = sess.EachFlags(ctx, set, 0, func(provider.FlagUpdate) error { return nil })
		_, _ = sess.moveNative(ctx, set, "Archive")
		if part, err := sess.FetchRaw(ctx, 8, 1<<20); err == nil {
			_ = part.Body.Close()
		}
		if idle, err := sess.Idle(ctx); err == nil {
			_ = idle.Stop()
		}
		sess.hangUp()
		_ = sess.Close()

		runtime.ReadMemStats(&after)
		if took := time.Since(started); took > 15*time.Second {
			t.Errorf("it took %s", took)
		}
		if used := after.TotalAlloc - before.TotalAlloc; used > 64<<20 {
			t.Errorf("%d MB for %d bytes", used>>20, len(said))
		}
	})
}
