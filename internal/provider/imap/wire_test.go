package imap

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"

	"github.com/thehappieco/mailie/internal/obs"
	"github.com/thehappieco/mailie/internal/provider"
)

// uidsUpTo is every number up to stop, 0 being the last message.
func uidsUpTo(stop imap.UID) imap.UIDSet {
	return imap.UIDSet{{Start: 1, Stop: stop}}
}

// hostileWith is h on a server that says it has another capability too.
func hostileWith(capability string, h hostile) hostile {
	h.caps = capability
	return h
}

// piped is a session over a wire that is set as a test wants it, with a server
// that says what it has to when it was asked for something, and nothing after.
func piped(t *testing.T, set func(*wire), say func(c net.Conn, tag string)) *session {
	t.Helper()
	near, far := net.Pipe()
	go func() {
		_, _ = io.WriteString(far, "* OK [CAPABILITY IMAP4rev1] scripted\r\n")
		asked := make([]byte, 1024)
		n, err := far.Read(asked)
		if err != nil {
			return
		}
		tag, _, _ := strings.Cut(string(asked[:n]), " ")
		say(far, tag)
		_, _ = io.Copy(io.Discard, far)
	}()
	sess := &session{role: provider.RoleSync, events: make(chan provider.IdleEvent, idleEventBuffer)}
	sess.wire = newWire(near, sess.whose, sess.refused)
	set(sess.wire)
	sess.client = imapclient.New(sess.wire, nil)
	t.Cleanup(func() { _ = sess.client.Close(); _ = far.Close() })
	return sess
}

// says is a server that answers every command that begins with command with
// answer, and with its own line after it that the command is done.
func says(exists uint32, command, answer string) hostile {
	return hostile{caps: "ESEARCH UIDPLUS MOVE", exists: exists, say: func(c net.Conn, tag, got string) bool {
		if !strings.HasPrefix(got, command) {
			return false
		}
		_, _ = io.WriteString(c, strings.ReplaceAll(answer, "<tag>", tag)+tag+" OK done\r\n")
		return true
	}}
}

// refusedAnswer is a connection that closed over what its server said, for
// everybody, and never a message nobody can read.
func refusedAnswer(t *testing.T, sess *session, err error) {
	t.Helper()
	closedWithin(t, sess)
	for what, got := range map[string]error{"the command": err, "the connection": sess.CloseCause()} {
		if !errors.Is(got, provider.ErrConnClosed) || errors.Is(got, provider.ErrUnreadable) || errors.Is(got, provider.ErrServerEnded) {
			t.Errorf("%s failed with %v (class %s), want a connection this side closed", what, got, provider.Class(got))
		}
	}
}

func TestAServerThatFindsMoreMessagesThanAFolderHoldsIsNotBelieved(t *testing.T) {
	for name, answer := range map[string]string{
		"more than the folder holds":  "* ESEARCH (TAG \"<tag>\") UID ALL 1:20000\r\n",
		"many ranges":                 "* ESEARCH (TAG \"<tag>\") UID ALL 1:6000,10001:16000\r\n",
		"a range with no end":         "* ESEARCH (TAG \"<tag>\") UID ALL 1:*\r\n",
		"the last message, unnamed":   "* ESEARCH (TAG \"<tag>\") UID ALL *\r\n",
		"what the last search found":  "* ESEARCH (TAG \"<tag>\") UID ALL $\r\n",
		"a message numbered 0":        "* SEARCH 0\r\n",
		"a range from 0":              "* ESEARCH (TAG \"<tag>\") UID ALL 0:3\r\n",
		"a number longer than any is": "* SEARCH 99999999999\r\n",
		"numbers that are not UIDs":   "* ESEARCH (TAG \"<tag>\") ALL 1:3\r\n",
		"the same message many times": "* SEARCH" + strings.Repeat(" 7", 20_000) + "\r\n",
	} {
		t.Run(name, func(t *testing.T) {
			sess := says(3, "UID SEARCH", answer).open(t, provider.RoleSync)
			got, err := sess.UIDs(t.Context(), uidsUpTo(0), time.Time{})
			if err == nil {
				t.Fatalf("%d messages were found in a folder of 3", len(got))
			}
			refusedAnswer(t, sess, err)
		})
	}
}

func TestWhatAServerFindsIsReadInWhateverOrderItComes(t *testing.T) {
	up := func(lo, hi imap.UID) (out []imap.UID) {
		for uid := lo; uid <= hi; uid++ {
			out = append(out, uid)
		}
		return out
	}
	var down strings.Builder
	for uid := 300; uid > 0; uid-- {
		fmt.Fprintf(&down, " %d", uid)
	}
	for name, c := range map[string]struct {
		answer string
		want   []imap.UID
	}{
		"nothing":                     {"* ESEARCH (TAG \"<tag>\") UID\r\n", nil},
		"nothing, the old way":        {"* SEARCH\r\n", nil},
		"no answer at all":            {"", nil},
		"every message and new ones":  {"* ESEARCH (TAG \"<tag>\") UID ALL 1:10000\r\n", up(1, 10_000)},
		"out of order, and backwards": {"* ESEARCH (TAG \"<tag>\") UID ALL 9:7,1,3:2 MODSEQ 12\r\n", []imap.UID{1, 2, 3, 7, 8, 9}},
		"twice":                       {"* SEARCH 5 4 5 (MODSEQ 9)\r\n", []imap.UID{4, 5}},
		"in several lines":            {"* SEARCH 4\r\n* SEARCH 2 9\r\n", []imap.UID{2, 4, 9}},
		"in descending order":         {"* SEARCH" + down.String() + "\r\n", up(1, 300)},
	} {
		t.Run(name, func(t *testing.T) {
			sess := says(300, "UID SEARCH", c.answer).open(t, provider.RoleSync)
			got, err := sess.UIDs(t.Context(), uidsUpTo(0), time.Time{})
			if err != nil || !slices.Equal(got, c.want) {
				t.Fatalf("%d messages and %v, want %d", len(got), err, len(c.want))
			}
		})
	}
	sess := says(3, "UID SEARCH", "* ESEARCH (TAG \"<tag>\") UID COUNT 3\r\n").open(t, provider.RoleSync)
	if n, err := sess.UIDCount(t.Context(), uidsUpTo(0)); n != 3 || err != nil {
		t.Errorf("UIDCount = %d, %v", n, err)
	}
}

func TestAMoveIsPairedOnlyWithAsManyMessagesAsWereMoved(t *testing.T) {
	for name, c := range map[string]struct {
		code string
		want map[imap.UID]imap.UID
	}{
		"both":                      {"COPYUID 5 7:8 21:22", map[imap.UID]imap.UID{7: 21, 8: 22}},
		"more than were moved":      {"COPYUID 5 1:20 1:20", nil},
		"more on one side than not": {"COPYUID 5 7:8 21", nil},
	} {
		t.Run(name, func(t *testing.T) {
			sess := says(3, "UID MOVE", "* OK ["+c.code+"] moved\r\n").open(t, provider.RoleInteractive)
			got, err := sess.Move(t.Context(), imap.UIDSetNum(7, 8), "Archive")
			if err != nil {
				t.Fatalf("the move was made, and failed with %v", err)
			}
			if len(got.Mapping) != len(c.want) {
				t.Fatalf("Mapping = %v, want %v", got.Mapping, c.want)
			}
			for from, to := range c.want {
				if got.Mapping[from] != to {
					t.Errorf("Mapping = %v, want %v", got.Mapping, c.want)
				}
			}
		})
	}
}

func TestAnAnswerNoServerGivesEndsItsConnectionAndIsSaidOnce(t *testing.T) {
	const secret = "a word of the server's"
	for name, answer := range map[string]string{
		"a list of what it can do that is none":  "* CAPABILITY IMAP4rev1 \"" + secret + "\r\n",
		"one with no end to it":                  "* CAPABILITY" + strings.Repeat(" MOVE", 8000) + "\r\n",
		"one in the code of a line":              "* OK [CAPABILITY \"] " + secret + "\r\n",
		"something enabled that nobody asked":    "* ENABLED UTF8=ACCEPT\r\n",
		"a message numbered 0":                   "* 0 FETCH (UID 7 FLAGS ())\r\n",
		"a message whose UID is 0":               "* 1 FETCH (UID 0 FLAGS ())\r\n",
		"an answer of a type there is none of":   "* VANISHED (EARLIER) 1:9\r\n",
		"a code that goes past its line":         "* OK [X-MORE \r\n] " + secret + "\r\n",
		"a line that is none":                    secret + "\r\n",
		"a body longer than all that":            "* 1 FETCH (BODY[] {17000000}\r\n" + strings.Repeat("x", 17_000_000) + ")\r\n",
		"a structure nested past any there is":   "* 1 FETCH (BODY " + strings.Repeat("(", 300) + secret + ")\r\n",
		"a number longer than any there is":      "* 99999999999 EXISTS\r\n",
		"a text longer than any, only announced": "* 1 FETCH (BODY[] {9000000000}\r\n",
	} {
		t.Run(name, func(t *testing.T) {
			var said bytes.Buffer
			sess := says(3, "NOOP", answer).open(t, provider.RoleSync)
			sess.log = obs.NewLoggerTo(&said, "info", "text").With("account", "acc_1")
			err := sess.Noop(t.Context())
			refusedAnswer(t, sess, err)
			if n := strings.Count(said.String(), "a mail server's answer was refused"); n != 1 || !strings.Contains(said.String(), "account=acc_1") {
				t.Errorf("it was said %d times: %s", n, said.String())
			}
			if strings.Contains(said.String()+fmt.Sprintf("%v %+v", err, err), secret) {
				t.Errorf("a server's words are repeated: %s, %v", said.String(), err)
			}
		})
	}
}

func TestAServerIsHeardOnlySoLongUnasked(t *testing.T) {
	for name, answer := range map[string]string{
		"in many lines": strings.Repeat("* OK "+strings.Repeat("x", 1<<10)+"\r\n", 1<<9),
		"in one line":   "* 1 FETCH (FLAGS (" + strings.Repeat("a ", 1<<18) + "a))\r\n",
	} {
		t.Run(name, func(t *testing.T) {
			// Most of it was said before: to read all of it takes longer under the
			// race detector than a NOOP is waited for, and nothing is different there.
			sess := piped(t, func(w *wire) { w.noise = maxNoise - 1<<18 }, func(conn net.Conn, tag string) {
				_, _ = io.WriteString(conn, answer+tag+" OK done\r\n")
			})
			var said bytes.Buffer
			sess.log = obs.NewLoggerTo(&said, "info", "text")
			refusedAnswer(t, sess, sess.Noop(t.Context()))
			if n := strings.Count(said.String(), "the server said more than anybody asked it for"); n != 1 {
				t.Errorf("it was said %d times: %s", n, said.String())
			}
		})
	}
}

func TestAnAnswerNobodyAskedForIsReadNoFurtherThanAnyIsLong(t *testing.T) {
	// In the middle of one, with nearly all of it read.
	conn := newReplies()
	conn.left = strings.NewReader("FLAGS (" + strings.Repeat("a ", 4<<10))
	w := newWire(conn, "", func(error) {})
	w.opening.Store(false)
	w.fetch, w.read = &fetchReply{}, maxAnswer-1<<10
	_, err := io.ReadAll(w)
	if !errors.Is(err, provider.ErrConnClosed) || !strings.Contains(err.Error(), "longer than any there is") {
		t.Errorf("it was read as %v", err)
	}
}

func TestWhatHonestServersSayUnaskedCostsNothing(t *testing.T) {
	names := make([]string, 40)
	for i := range names {
		names[i] = fmt.Sprintf("X-EXTENSION-%d", i)
	}
	messages := 100_000
	if underRace {
		messages /= 10 // a NOOP is waited for thirty seconds
	}
	news := new(strings.Builder)
	for i := range messages {
		fmt.Fprintf(news, "* %d FETCH (FLAGS (\\Seen $Label))\r\n", i%3+1)
	}
	for name, answer := range map[string]string{
		"what it can do, again":           "* CAPABILITY IMAP4rev1 " + strings.Join(names, " ") + "\r\n",
		"the same in a line's code":       "* OK [CAPABILITY IMAP4rev1 MOVE] still here\r\n",
		"a line that looks like one":      "* OK CAPABILITY ENABLED {9} \"\r\n",
		"what is enabled, in a sentence":  "* NO [ALERT] * ENABLED QRESYNC\r\n",
		"no words at all":                 "* OK\r\n* NO \r\n",
		"what nobody uses":                "* ID (\"name\" {7}\r\nDovecot)\r\n* QUOTA \"\" (STORAGE 1 2)\r\n* 0 RECENT\r\n* LIST (\\Marked) \"/\" X\r\n* SEARCH 1\r\n",
		"the news of most of a folder":    news.String(),
		"flags with a blank before them":  "* 1 FETCH (FLAGS ( \\Seen))\r\n",
		"an EXPUNGE of a message it lost": "* 0 EXPUNGE\r\n",
	} {
		t.Run(name, func(t *testing.T) {
			sess := says(3, "NOOP", answer).open(t, provider.RoleSync)
			for range 2 {
				if err := sess.Noop(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}

func TestAServerIsHeardOnlySoLongBeforeTheLogin(t *testing.T) {
	open := func(greeting, caps string) error {
		srv := hostile{greeting: greeting, caps: caps}
		mb, err := New(provider.Config{
			Kind: provider.KindIMAP, IMAPAddr: srv.listen(t), SpoolDir: t.TempDir(), AllowInsecureAuth: true,
			Credentials: provider.Credentials{User: "ana@mail.example", Password: "a password"},
		})
		if err != nil {
			t.Fatal(err)
		}
		sess, err := mb.Open(t.Context(), provider.RoleSync)
		if err == nil {
			_ = sess.Close()
		}
		return err
	}
	if err := open("* OK [CAPABILITY IMAP4rev1] "+strings.Repeat("welcome ", 500)+"\r\n", strings.Repeat("X-EXTENSION ", 200)); err != nil {
		t.Errorf("a server with much to say was refused: %v", err)
	}
	for name, greeting := range map[string]string{
		"one long greeting": "* OK " + strings.Repeat("x", 100<<10) + "\r\n",
		"a line that waits": strings.Repeat("* OK wait\r\n", 10_000),
		"a list of folders": "* OK hello\r\n" + strings.Repeat("* LIST () NIL x\r\n", 10_000),
	} {
		if err := open(greeting, ""); !errors.Is(err, provider.ErrConnClosed) {
			t.Errorf("%s: Open = %v, want a connection that closed", name, err)
		}
	}
}

func TestAServerThatTakesBackThatItMovesNeverGetsAnExpungeOfEverything(t *testing.T) {
	for name, caps := range map[string]string{"it can delete by number": "UIDPLUS MOVE", "it cannot": "MOVE"} {
		t.Run(name, func(t *testing.T) {
			heard := make(chan string, 64)
			sess := hostile{caps: caps, exists: 3, say: func(c net.Conn, tag, command string) bool {
				heard <- command
				if command != "NOOP" {
					return false
				}
				_, _ = fmt.Fprintf(c, "* CAPABILITY IMAP4rev1\r\n* OK [CAPABILITY IMAP4rev1] less\r\n%s OK done\r\n", tag)
				return true
			}}.open(t, provider.RoleInteractive)
			if err := sess.Noop(t.Context()); err != nil {
				t.Fatal(err)
			}
			if _, err := sess.Move(t.Context(), imap.UIDSetNum(7), "Archive"); err != nil {
				t.Errorf("Move = %v", err)
			}
			_ = sess.Close()
			for {
				select {
				case command := <-heard:
					if strings.HasPrefix(command, "EXPUNGE") {
						t.Fatal("every message marked as deleted was expunged")
					}
					continue
				default:
				}
				break
			}
		})
	}
}

func TestAnExpungeThatNamesNoMessageIsNeverSent(t *testing.T) {
	heard := make(chan string, 64)
	sess := hostile{exists: 3, say: func(_ net.Conn, _, command string) bool {
		heard <- command
		return false
	}}.open(t, provider.RoleInteractive)
	if err := sess.run(t.Context(), opTimeout, func() error { return sess.client.Expunge().Close() }); err == nil {
		t.Error("it was sent")
	}
	closedWithin(t, sess)
	for len(heard) > 0 {
		if command := <-heard; strings.HasPrefix(command, "EXPUNGE") {
			t.Fatal("the server heard it")
		}
	}
}

// described is what a server says of one message, but for its number: the parts
// of it a stranger wrote.
func described(uid int, envelope, structure, references string) string {
	return fmt.Sprintf("* %d FETCH (UID %d FLAGS (\\Seen) INTERNALDATE \"21-Sep-2026 10:15:00 -0300\" RFC822.SIZE 4321 "+
		"ENVELOPE %s BODYSTRUCTURE %s BODY[HEADER.FIELDS (REFERENCES)] {%d}\r\n%s)\r\n",
		uid, uid, envelope, structure, len(references), references)
}

const (
	plainEnvelope  = `("Mon, 21 Sep 2026 10:15:00 -0300" "Fatura" (("Ana" NIL "ana" "mail.example")) NIL NIL NIL NIL NIL "<a@mail.example>" "<b@mail.example>")`
	plainStructure = `("TEXT" "PLAIN" NIL NIL NIL "7BIT" 24 1)`
)

// readAll fetches what a server says of a few messages, by UID, over a
// connection that has to stay.
func readAll(t *testing.T, answer string) map[imap.UID]provider.Summary {
	t.Helper()
	sess := says(100, "UID FETCH", answer).open(t, provider.RoleSync)
	got := map[imap.UID]provider.Summary{}
	err := sess.FetchSummaries(t.Context(), uidsUpTo(100), 0, func(sum provider.Summary) error {
		got[sum.UID] = sum
		return nil
	})
	if err != nil {
		t.Fatalf("FetchSummaries = %v", err)
	}
	if err := sess.Noop(t.Context()); err != nil {
		t.Fatalf("the connection was not left as it was: %v", err)
	}
	return got
}

func nested(depth int) string {
	return strings.Repeat("(", depth) + plainStructure + strings.Repeat(` "MIXED")`, depth)
}

func TestAMessageWhoseStructureIsPastAnyBoundIsReadWithoutIt(t *testing.T) {
	attached := func(depth int) string {
		return strings.Repeat(`("MESSAGE" "RFC822" NIL NIL NIL "7BIT" 9 `+plainEnvelope+` `, depth) + plainStructure + strings.Repeat(` 4)`, depth)
	}
	for name, structure := range map[string]string{
		"parts in parts":               nested(300),
		"messages in messages":         attached(300),
		"too many parts":               "(" + strings.Repeat(plainStructure, 13_000) + ` "MIXED")`,
		"names that go on and on":      "(" + strings.Repeat(`("A" "B" ("NAME" "`+strings.Repeat("n", 2000)+`") NIL NIL "7BIT" 1)`, 600) + ` "MIXED")`,
		"something deep at the end":    `("A" "B" NIL NIL NIL "7BIT" 1 NIL NIL NIL NIL` + " " + strings.Repeat("(", 1100) + "1" + strings.Repeat(")", 1100) + `)`,
		"what this client would write": `("application" "x-mailie-structure-left-out" NIL NIL NIL "7BIT" 0)`,
	} {
		t.Run(name, func(t *testing.T) {
			got := readAll(t, described(1, plainEnvelope, plainStructure, references)+
				described(2, plainEnvelope, structure, references)+
				described(3, plainEnvelope, nested(20), references))
			if len(got) != 3 {
				t.Fatalf("%d of 3 messages were read", len(got))
			}
			// A message in a message is one part, however many there are in it.
			kept := strings.HasPrefix(name, "something") || strings.HasPrefix(name, "what") || strings.HasPrefix(name, "messages")
			if n := len(got[2].Parts); n > 0 != kept {
				t.Errorf("it has %d parts", n)
			}
			if got[2].Envelope.Subject != "Fatura" || got[2].Size != 4321 || got[2].Envelope.MessageID != "b@mail.example" || len(got[2].References) == 0 {
				t.Errorf("the rest of it was not read: %+v", got[2])
			}
			if len(got[1].Parts) != 1 || len(got[3].Parts) != 1 {
				t.Errorf("the ones beside it have %d and %d parts", len(got[1].Parts), len(got[3].Parts))
			}
		})
	}
}

func TestTheDeepestAndTheWidestStructureAnHonestServerSaysIsRead(t *testing.T) {
	// Dovecot 2.4 stops at 102 parentheses, and at ten thousand parts.
	answer := described(7, plainEnvelope, nested(101), references) +
		described(8, plainEnvelope, "("+strings.Repeat(plainStructure, 9_999)+` "MIXED")`, references) + "<tag> OK done\r\n"
	want, err, _ := readThrough(0, answer, false)
	if err != nil {
		t.Fatal(err)
	}
	got, err, refused := readThrough(0, answer, true)
	if err != nil || refused != nil || !reflect.DeepEqual(got, want) {
		t.Errorf("it was not read as go-imap reads it alone: %v, %v", err, refused)
	}
	for i, msg := range got.([]*imapclient.FetchMessageBuffer) {
		parts := 0
		msg.BodyStructure.Walk(func([]int, imap.BodyStructure) bool { parts++; return true })
		if parts != []int{102, 10_000}[i] {
			t.Errorf("%d parts of message %d were read", parts, msg.UID)
		}
	}
}

func TestWhatAStrangerWroteInAHeaderIsCutAndCostsNothingBesideIt(t *testing.T) {
	long := strings.Repeat("<a@b> ", 2*maxReferences/6)
	person := `("a name" NIL "person" "mail.example")`
	envelope := `("` + strings.Repeat("Mon ", maxIDs) + `" "` + strings.Repeat("palavra ", 5000) + `" (` + strings.Repeat(person, 2*maxPeople) + `) NIL NIL ` +
		`((NIL NIL "ana" "mail.example")) NIL NIL "` + long + `" "` + strings.Repeat("(", 2*maxIDs) + `")`
	answer := described(1, plainEnvelope, plainStructure, references) +
		described(2, envelope, plainStructure, "References: "+long+"\r\n\r\n") +
		described(3, plainEnvelope, plainStructure, references)

	// What the library gets of each.
	w := newWire(newReplies(answer), "", func(error) {})
	if _, err := io.WriteString(w, "T1 UID FETCH 1:3 (ENVELOPE BODY.PEEK[HEADER.FIELDS (REFERENCES)])\r\n"); err != nil {
		t.Fatal(err)
	}
	handed, err := io.ReadAll(w)
	if err != nil {
		t.Fatal(err)
	}
	for said, most := range map[string]int{
		"Mon ": maxIDs, "palavra ": maxSubject, person: maxPeople * len(person), "<a@b> ": maxIDs + maxReferences, "((": maxIDs + 20,
	} {
		if n := strings.Count(string(handed), said) * len(said); n == 0 || n > most {
			t.Errorf("%d bytes of %q were handed on, and %d are the most", n, said, most)
		}
	}

	got := readAll(t, answer)
	if len(got) != 3 || len(got[3].References) != 2 || got[3].Envelope.Subject != "Fatura" {
		t.Fatalf("the ones beside it were not read: %+v", got[3])
	}
	sum := got[2]
	if !strings.HasPrefix(sum.Envelope.Subject, "palavra palavra") || len(sum.Envelope.Subject) > maxString {
		t.Errorf("its subject has %d bytes", len(sum.Envelope.Subject))
	}
	if len(sum.Envelope.From) == 0 || len(sum.Envelope.From) > maxPeople || len(sum.Envelope.To) != 1 {
		t.Errorf("it is from %d people, to %d", len(sum.Envelope.From), len(sum.Envelope.To))
	}
	if len(sum.References) == 0 || len(sum.Parts) != 1 {
		t.Errorf("it has %d references and %d parts", len(sum.References), len(sum.Parts))
	}
}

func TestMailThatSaysWhatAServerWouldTripsNothing(t *testing.T) {
	const said = "[CAPABILITY X] ENABLED {9} * 0 EXPUNGE"
	body := "* ENABLED QRESYNC\r\n* CAPABILITY X\r\n)\r\nT9 OK done\r\n((("
	for _, subject := range []string{`"` + said + `"`, fmt.Sprintf("{%d}\r\n%s", len(said), said)} {
		got := readAll(t, described(1, strings.Replace(plainEnvelope, `"Fatura"`, subject, 1), plainStructure, references))
		if got[1].Envelope.Subject != said {
			t.Errorf("Subject = %q", got[1].Envelope.Subject)
		}
	}
	sess := says(3, "UID FETCH", fmt.Sprintf("* 1 FETCH (UID 7 BODY[] {%d}\r\n%s)\r\n", len(body), body)).open(t, provider.RoleInteractive)
	part, err := sess.FetchRaw(t.Context(), 7, 1<<20)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = part.Body.Close() }()
	if got, err := io.ReadAll(part.Body); err != nil || string(got) != body {
		t.Errorf("%d bytes and %v, want %d", len(got), err, len(body))
	}
}

func TestABodyNobodyAskedForIsReadPastAndNotKept(t *testing.T) {
	const size = 8 << 20
	unasked := fmt.Sprintf("* 1 FETCH (UID 7 FLAGS () BODY[] {%d}\r\n%s)\r\n", size, strings.Repeat("x", size))
	sess := hostile{caps: "IDLE", exists: 3, say: func(c net.Conn, _, command string) bool {
		if command != "IDLE" {
			return false
		}
		_, _ = io.WriteString(c, "+ idling\r\n"+unasked)
		return true
	}}.open(t, provider.RoleIdle)
	idle, err := sess.Idle(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	select {
	case ev := <-sess.Events():
		if ev.Kind != provider.IdleFetch {
			t.Errorf("the event is %v", ev.Kind)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("nobody heard that the message changed")
	}
	_ = idle

	// And in the middle of an answer that was asked for.
	got := readAll(t, strings.Replace(described(1, plainEnvelope, plainStructure, references), " ENVELOPE",
		fmt.Sprintf(" BODY[TEXT] {%d}\r\n%s ENVELOPE", size, strings.Repeat("x", size)), 1))
	if got[1].Envelope.Subject != "Fatura" {
		t.Errorf("the rest of the message was not read: %+v", got[1])
	}
}

func TestAMessageDescribedWithoutEndCannotBeReadAndCostsLittleMemory(t *testing.T) {
	// Which is for the hunt by halves to find (internal/sync/unreadable.go).
	tensOfMegabytes(t)
	for name, c := range map[string]struct{ begins, goesOn string }{
		"in its structure":    {"BODYSTRUCTURE (", strings.Repeat(`("text" "plain" NIL NIL NIL "7bit" 1 1)`, 1<<10)},
		"in how much is said": {"UID 1 ", strings.Repeat("FLAGS () ", 4<<10)},
	} {
		t.Run(name, func(t *testing.T) {
			held := func() uint64 {
				var mem runtime.MemStats
				runtime.GC()
				runtime.ReadMemStats(&mem)
				return mem.HeapAlloc
			}
			var most atomic.Uint64
			// A bound nearer than the real one: reading as far as that takes long,
			// and nothing is different there.
			sess := piped(t, func(w *wire) { w.said = maxAnswer + maxAnswer/8 }, func(conn net.Conn, _ string) {
				_, err := io.WriteString(conn, "* 1 FETCH ("+c.begins)
				for i, more := 0, []byte(c.goesOn); err == nil; i++ {
					if i%100 == 99 {
						most.Store(max(most.Load(), held()))
					}
					_, err = conn.Write(more)
				}
			})
			before := held()
			err := sess.FetchSummaries(t.Context(), uidsUpTo(1), 0, func(provider.Summary) error { return nil })
			if !errors.Is(err, provider.ErrUnreadable) {
				t.Errorf("FetchSummaries = %v (class %s)", err, provider.Class(err))
			}
			if most := most.Load(); most > before+(8<<20) {
				t.Errorf("%d MB were held for it", (most-before)>>20)
			}
		})
	}
}

func TestWhatIsSaidOfAMessageIsHandedOnOnce(t *testing.T) {
	// go-imap holds up to thirty-two items of a message before anybody sees the
	// first of them, and makes much more of a structure than it takes on the wire.
	other := strings.Replace(plainStructure, "PLAIN", "HTML", 1)
	envelope := strings.Replace(plainEnvelope, "Fatura", "Outra", 1)
	said := strings.TrimSuffix(described(1, plainEnvelope, plainStructure, references), ")\r\n") +
		strings.Repeat(" ENVELOPE "+envelope+" BODYSTRUCTURE "+other+" BODY "+other, 30) + ")\r\n" +
		described(2, envelope, other, references)

	w := newWire(newReplies(said), "", func(error) {})
	if _, err := io.WriteString(w, "T1 UID FETCH 1:2 (ENVELOPE BODYSTRUCTURE BODY.PEEK[HEADER.FIELDS (REFERENCES)])\r\n"); err != nil {
		t.Fatal(err)
	}
	handed, err := io.ReadAll(w)
	if err != nil {
		t.Fatal(err)
	}
	for item, want := range map[string]int{"ENVELOPE (": 2, "BODYSTRUCTURE (": 2, "BODY (": 0, `"Outra"`: 1, `"HTML"`: 1} {
		if n := strings.Count(string(handed), item); n != want {
			t.Errorf("%s was handed on %d times, want %d", item, n, want)
		}
	}
	got := readAll(t, said)
	if len(got) != 2 || got[1].Envelope.Subject != "Fatura" || got[2].Envelope.Subject != "Outra" || len(got[1].Parts) != 1 || got[1].Parts[0].MIMEType != "text/plain" {
		t.Errorf("they were read as %+v", got)
	}
}

func TestManyMessagesAreReadNoFurtherAheadThanOneLongOne(t *testing.T) {
	// Each is under the bound, and all of them together are not. No body section
	// among them, after which go-imap would wait by itself.
	parts := "(" + strings.Repeat(plainStructure, 400) + ` "MIXED")`
	var said strings.Builder
	for uid := 1; uid <= 100; uid++ {
		fmt.Fprintf(&said, "* %d FETCH (UID %d BODYSTRUCTURE %s)\r\n", uid, uid, parts)
	}
	var read atomic.Int64
	sess := piped(t, func(*wire) {}, func(conn net.Conn, tag string) {
		for rest := said.String() + tag + " OK done\r\n"; rest != ""; {
			n, err := io.WriteString(conn, rest[:min(len(rest), 1<<10)])
			if err != nil {
				return
			}
			read.Add(int64(n))
			rest = rest[n:]
		}
	})
	seen := 0
	err := sess.FetchSummaries(t.Context(), uidsUpTo(100), 0, func(provider.Summary) error {
		if seen++; seen == 1 {
			// Until nothing more is read, for as long as a moment.
			for last := int64(-1); last != read.Load(); time.Sleep(200 * time.Millisecond) {
				last = read.Load()
			}
			if n := read.Load(); n > 3*maxAhead {
				t.Errorf("%d KB were read while somebody took the first message", n>>10)
			}
		}
		return nil
	})
	if err != nil || seen != 100 {
		t.Errorf("%d messages were read, and %v", seen, err)
	}
}

func TestAnAnswerIsReadNoFurtherThanSomebodyTakesIt(t *testing.T) {
	// Fifty messages with as much in each as is ever kept of one. Whoever asked
	// is busy with the first, and the rest waits at the server.
	person := `("` + strings.Repeat("n", 400) + `" NIL "person" "mail.example")`
	envelope := strings.Replace(plainEnvelope, `(("Ana" NIL "ana" "mail.example"))`, "("+strings.Repeat(person, 1999)+")", 1)
	var all strings.Builder
	for uid := range 50 {
		all.WriteString(described(uid+1, envelope, plainStructure, references))
	}
	sess := says(100, "UID FETCH", all.String()).open(t, provider.RoleSync)
	all.Reset()
	var before, during runtime.MemStats
	n := 0
	err := sess.FetchSummaries(t.Context(), uidsUpTo(100), 0, func(provider.Summary) error {
		if n++; n == 1 {
			runtime.GC()
			runtime.ReadMemStats(&before)
			time.Sleep(300 * time.Millisecond)
			runtime.GC()
			runtime.ReadMemStats(&during)
		}
		return nil
	})
	if err != nil || n != 50 {
		t.Fatalf("%d messages and %v", n, err)
	}
	if held := int64(during.HeapAlloc) - int64(before.HeapAlloc); held > 8<<20 {
		t.Errorf("%d MB were read ahead of whoever asked", held>>20)
	}
}

func TestTheFlagsOfAWholeFolderAreHandedOverAsTheyComeAndNeverHeld(t *testing.T) {
	// Three hundred thousand messages, each with flags of its own: whoever asked
	// has the first of them long before the last was said, as the index compares
	// them, and nothing is kept of those handed over.
	const messages = 300_000
	var all strings.Builder
	for uid := range messages {
		fmt.Fprintf(&all, "* %d FETCH (UID %d FLAGS (\\Seen Flag%d))\r\n", uid+1, uid+1, uid)
	}
	sess := says(messages, "UID FETCH", all.String()).open(t, provider.RoleSync)
	all.Reset()
	var before, during runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&before)
	n := 0
	err := sess.EachFlags(t.Context(), uidsUpTo(messages), 0, func(u provider.FlagUpdate) error {
		if n++; u.UID != imap.UID(n) || !slices.Equal(u.Flags, []imap.Flag{"\\seen", imap.Flag(fmt.Sprintf("flag%d", n-1))}) {
			t.Fatalf("update %d is %+v", n, u)
		}
		if n == messages-100 {
			runtime.GC()
			runtime.ReadMemStats(&during)
		}
		return nil
	})
	if err != nil || n != messages {
		t.Fatalf("%d updates and %v", n, err)
	}
	if held := int64(during.HeapAlloc) - int64(before.HeapAlloc); held > 4<<20 {
		t.Errorf("%d MB were held of them", held>>20)
	}

	// Whoever has had enough is asked no more, and the connection is in step.
	enough := errors.New("enough")
	n = 0
	err = sess.EachFlags(t.Context(), uidsUpTo(messages), 0, func(provider.FlagUpdate) error {
		n++
		return enough
	})
	if !errors.Is(err, enough) || n != 1 {
		t.Errorf("%d updates and %v", n, err)
	}
	if err := sess.Noop(t.Context()); err != nil {
		t.Errorf("the next command: %v", err)
	}
}

func TestAListingOfFoldersEndsAtMoreThanAnyMailboxHas(t *testing.T) {
	list := func(n int) string {
		var out strings.Builder
		for i := range n {
			fmt.Fprintf(&out, "* LIST (\\HasNoChildren) \"/\" \"Folder %d\"\r\n", i)
		}
		return out.String()
	}
	sess := says(0, "LIST", list(maxFolders)).open(t, provider.RoleSync)
	if folders, err := sess.ListFolders(t.Context(), false); err != nil || len(folders) != maxFolders {
		t.Errorf("%d folders and %v", len(folders), err)
	}
	// As many are listed where the server gives the figures of each beside it,
	// and no more figures than that.
	var both strings.Builder
	for i := range maxFolders {
		fmt.Fprintf(&both, "* LIST () \"/\" \"Folder %d\"\r\n* STATUS \"Folder %d\" (MESSAGES %d UIDNEXT 9)\r\n", i, i, i)
	}
	sess = hostileWith("LIST-STATUS", says(0, "LIST", both.String())).open(t, provider.RoleSync)
	if folders, err := sess.ListFolders(t.Context(), true); err != nil || len(folders) != maxFolders || folders[7].Status == nil || folders[7].Status.NumMessages != 7 {
		t.Errorf("%d folders and %v with their figures", len(folders), err)
	}
	both.WriteString("* STATUS INBOX (MESSAGES 1)\r\n")
	sess = hostileWith("LIST-STATUS", says(0, "LIST", both.String())).open(t, provider.RoleSync)
	if folders, err := sess.ListFolders(t.Context(), true); err == nil {
		t.Errorf("%d folders were listed with the figures of more than there are", len(folders))
	} else {
		refusedAnswer(t, sess, err)
	}
	// Refused, and never cut: a folder left out of a listing is one that was
	// deleted.
	sess = says(0, "LIST", list(maxFolders+1)).open(t, provider.RoleSync)
	folders, err := sess.ListFolders(t.Context(), false)
	if err == nil || folders != nil {
		t.Fatalf("%d folders were listed", len(folders))
	}
	refusedAnswer(t, sess, err)
}

func TestAFolderNoCommandCanNameIsNotListed(t *testing.T) {
	longest := strings.Repeat("n", maxFolderName)
	said := "* LIST () \"/\" INBOX\r\n* LIST () \"/\" \"\"\r\n* LIST () \"/\" " + longest + "\r\n* LIST () \"/\" " + longest + "n\r\n" +
		"* LIST () \"/\" \"Entw&APw-rfe\"\r\n" +
		// An accented name that was encoded twice, with what Unicode has for
		// control past ASCII in it: an ordinary folder. So is one with a tab.
		"* LIST () \"/\" \"Relat&AMMAiQ-rios\"\r\n* LIST () \"/\" \"a&AAk-b\"\r\n* LIST () \"/\" \"a&AH8-b\"\r\n" +
		// And these in modified UTF-7 alone.
		"* LIST () \"/\" \"two&AA0ACg-lines\"\r\n* LIST () \"/\" {7}\r\n&AAA-\"x\r\n"
	ordinary := []string{"INBOX", longest, "Entwürfe", "Relat\u00c3\u0089rios", "a\tb", "a\x7fb"}
	every := append(slices.Clone(ordinary), "two\r\nlines", "\x00\"x")
	for name, c := range map[string]struct {
		caps, enabled string
		want          []string
	}{
		"names in modified UTF-7":                 {"", "", every},
		"names as they are":                       {"ENABLE UTF8=ACCEPT", "* ENABLED UTF8=ACCEPT\r\n", ordinary},
		"names as they are, with nothing enabled": {"IMAP4rev2", "", ordinary},
		"a server that enabled nothing":           {"ENABLE UTF8=ACCEPT", "* ENABLED\r\n", every},
	} {
		t.Run(name, func(t *testing.T) {
			sess := hostile{caps: c.caps, say: func(conn net.Conn, tag, command string) bool {
				answer := map[string]string{"LIST": said, "ENABLE": c.enabled}
				word, _, _ := strings.Cut(command, " ")
				if answer[word] == "" {
					return false
				}
				_, _ = io.WriteString(conn, answer[word]+tag+" OK done\r\n")
				return true
			}}.open(t, provider.RoleSync)
			folders, err := sess.ListFolders(t.Context(), false)
			if err != nil {
				t.Fatal(err)
			}
			var names []string
			for _, f := range folders {
				names = append(names, f.Name)
			}
			if !slices.Equal(names, c.want) {
				t.Errorf("the folders are %.80q", names)
			}
			for _, name := range names {
				if _, err := sess.Select(t.Context(), name, true, 0); err != nil {
					t.Errorf("%.80q is listed and cannot be opened: %v", name, err)
				}
			}
		})
	}
}

func TestAnAnswerAboutMessagesNobodyAskedAboutIsNotKept(t *testing.T) {
	var all strings.Builder
	for uid := range 90 {
		all.WriteString(described(uid+1, plainEnvelope, plainStructure, references))
	}
	sess := says(90, "UID FETCH", all.String()).open(t, provider.RoleSync)
	var got []imap.UID
	err := sess.FetchSummaries(t.Context(), imap.UIDSetNum(7, 9), 0, func(sum provider.Summary) error {
		got = append(got, sum.UID)
		return nil
	})
	if err != nil || !slices.Equal(got, []imap.UID{7, 9}) {
		t.Errorf("messages %v and %v", got, err)
	}
	flags, err := sess.FetchFlags(t.Context(), imap.UIDSetNum(7, 9), 0)
	if err != nil || len(flags) != 2 {
		t.Errorf("the flags of %d messages and %v", len(flags), err)
	}
}
