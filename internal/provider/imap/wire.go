package imap

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/thehappieco/mailie/internal/provider"
)

// What a server may say in one connection. Whoever has an account names its
// server, and anybody may send a message through an honest one, so nothing a
// server says is taken on trust. Each figure is past what an honest server
// says, by the longest answers Dovecot 2.4 was made to give, and small beside
// what one connection may cost the daemon.
const (
	// maxAnswer is the most bytes of one answer, but for the body sections it
	// brings: three million numbers on one line. Of a message it is the most that
	// go-imap gets, and what is read of its description and left out may be more
	// (maxSection): a mail with many others in it takes several times its size.
	maxAnswer = 32 << 20
	// maxSection is the longest body section: five times the largest message
	// this server downloads for anybody.
	maxSection = 256 << 20
	// maxOpening is the most bytes before a folder is opened, or anything else
	// is asked for: a greeting, what the server can do, twice, and a login.
	maxOpening = 64 << 10
	// maxCaps is the longest list of what a server can do. The longest there
	// is takes one kilobyte.
	maxCaps = 16 << 10
	// maxWords is how much is kept of a sentence meant for people. The rest of
	// it is read and left out.
	maxWords = 1 << 10
	// maxWord is the longest word: a command's name, what a server can do.
	maxWord = 256
	// maxLine is the longest of the lines that hold a few words: the flags of
	// a folder, a folder's name, its figures, the numbers of the messages that
	// were moved.
	maxLine = 64 << 10
	// maxFolders is the most lines of one listing of the folders, or of their
	// figures. Exchange stops at ten thousand folders in a mailbox.
	maxFolders = 12_000
	// maxAttributes is how much is kept of what a folder is said to be, which
	// the index keeps too: more than twice every attribute there is a name for.
	maxAttributes = 512
	// maxFolder is the most messages one folder is believed to hold, whatever
	// it says: three times the largest anybody was seen to have.
	maxFolder = 3_000_000
	// arrivals is how many messages may arrive, past the ones a folder said it
	// holds, before the server says so.
	arrivals = 10_000
	// maxNoise and noiseRefill bound what a server says that nobody asked for,
	// for the life of a connection: the news of a hundred thousand messages
	// deleted at once is six megabytes at most.
	maxNoise    = 16 << 20
	noiseRefill = 16 << 10 // a second
	// answerTimeout is how long a server may say nothing in the middle of an
	// answer, and patience how long an answer may take in all, or a body section
	// in one: a long description over a slow line. Only the time this side waited
	// for the server counts. go-imap has the first for a whole answer, and the
	// second for a section.
	answerTimeout = 30 * time.Second
	patience      = 5 * time.Minute
)

// wire is the connection as go-imap has it. It reads what the server says as
// go-imap would, a line at a time or an item of a FETCH answer at a time, in
// memory that has a bound, and hands on the same thing written anew. What is
// past a bound never reaches the library: it is left out where that costs
// nothing but itself, and ends the connection anywhere else.
//
// It runs on no goroutine of its own: go-imap's reader is what calls Read, and
// whoever sends a command what calls Write.
//
// Its grammar is go-imap's own (imapwire.Decoder), byte by byte. A place where
// the two read the same bytes differently would be a way past every bound
// here, or would cut an honest answer, so each function below names the one it
// follows where that is not plain, and FuzzTheWireReadsAsTheLibraryDoes holds
// them together.
type wire struct {
	net.Conn
	in *bufio.Reader

	// For go-imap's reader alone.
	out     []byte // written anew, and not yet read by go-imap
	at      int    // how much of out it has read
	limit   int    // the most out may be
	mute    bool   // what is read now is not written to out
	over    bool   // something of this item or line was past a bound
	word    [16]byte
	wordLen int         // of the last string, its first bytes in word
	cut     bool        // the last string was longer than what was kept of it
	through int64       // left of a body section handed on as it comes
	fetch   *fetchReply // the FETCH answer being read
	ahead   int         // handed on of such answers that nobody may have taken yet
	read    int         // bytes of this answer, or of the whole opening
	began   int         // what read was when this answer began
	err     error       // what every read fails with, once one has
	greeted bool        // the server said its first line
	enabled bool        // an ENABLED answer came
	noise   float64     // bytes nobody asked for, less what time gave back
	noiseAt time.Time
	nodes   int  // of the structure being read
	open    int  // its parentheses that are not closed yet
	lenient bool // what cannot be read of it is left out (structure)

	said int // the most that is read of what is said of one message

	held    *held  // what this connection holds, among all of them
	whose   string // the workspace it is counted with
	stopped bool   // go-imap reads on only once somebody took what it had (fetchEnds)

	// How long the server is waited for (receive).
	pause, patience time.Duration
	left            time.Duration // of patience
	hurry           bool          // an answer began, and its time counts
	limited         bool          // the connection has a deadline

	opening atomic.Bool

	mu      sync.Mutex
	asked   []*asked
	exists  uint32
	found   numbers
	strange int // folders of the last LIST that were left out

	// For whoever writes, one at a time (go-imap's encMutex).
	line    []byte
	skip    int64 // left of a literal this side sends
	goes    bool  // the line goes on after a literal
	refused func(error)
	closed  chan struct{}
	once    sync.Once
}

// asked is a command this side sent and the server has not ended yet.
type asked struct {
	tag, name string
	// body is a FETCH of a body section, and headers one of some headers alone.
	body, headers bool
	answers       int
	figures       int // answers with the figures of a folder
	lastUID       uint32
	moved         int // see fetchReply
}

// newWire puts a wire over conn, a connection of whose mailbox. refused hears
// once what the wire itself ended the connection for, before anything fails with
// it.
func newWire(conn net.Conn, whose string, refused func(error)) *wire {
	w := &wire{Conn: conn, whose: whose, refused: refused, closed: make(chan struct{}), said: maxSection, pause: answerTimeout, patience: patience, held: byAll}
	w.held.joins(w)
	w.in = bufio.NewReaderSize(receiver{w}, 16<<10)
	w.opening.Store(true)
	return w
}

// receiver is the connection, as its wire reads it.
type receiver struct{ w *wire }

func (r receiver) Read(p []byte) (int, error) { return r.w.receive(p) }

// receive reads the connection for as long as there is patience for it. Between
// two answers a server may say nothing for as long as it likes.
func (w *wire) receive(p []byte) (int, error) {
	if !w.hurry {
		if w.limited {
			w.limited = false
			//nolint:errcheck // a connection that takes no deadline fails its next read
			_ = w.Conn.SetReadDeadline(time.Time{})
		}
		return w.Conn.Read(p)
	}
	if w.left <= 0 {
		return 0, os.ErrDeadlineExceeded
	}
	began := time.Now()
	w.limited = true
	//nolint:errcheck // as above
	_ = w.Conn.SetReadDeadline(began.Add(min(w.pause, w.left)))
	n, err := w.Conn.Read(p)
	w.left -= time.Since(began)
	return n, err
}

// SetReadDeadline does nothing: go-imap sets one for each answer it reads, by
// when it began to, and here the server's own time is what counts (receive).
func (w *wire) SetReadDeadline(time.Time) error { return nil }

// Close closes the connection, and says so to whoever waits for that (closed):
// go-imap says it only once its reader has stopped, which may be waiting for
// somebody to take what it read.
func (w *wire) Close() error {
	w.once.Do(func() {
		close(w.closed)
		w.held.leaves(w)
	})
	return w.Conn.Close()
}

func (w *wire) Read(p []byte) (int, error) {
	for {
		switch {
		case w.at < len(w.out):
			n := copy(p, w.out[w.at:])
			w.at += n
			return n, nil
		case w.through > 0 && w.err == nil:
			n, err := w.in.Read(p[:min(int64(len(p)), w.through)])
			w.through -= int64(n)
			w.err = err
			return n, err
		case w.err != nil:
			return 0, w.err
		}
		if w.at = 0; cap(w.out) > maxLine {
			w.out = nil // one long answer is not kept for the ones after it
		}
		w.out, w.limit, w.mute, w.over = w.out[:0], maxAnswer, false, false
		if w.stopped {
			w.stopped = false
			w.held.change(w, func(s *share) { s.said, s.kept = 0, min(s.kept+s.said, maxKept) })
		}
		if w.fetch != nil {
			w.fetchNext()
		} else {
			w.nextLine()
		}
		if w.err != nil {
			w.out = w.out[:0]
		}
	}
}

// refuse ends the connection over what the server sent. Every read fails with
// it from here on, which is what ends go-imap's reader, and the connection with
// it. why is this side's own words: none of the server's.
func (w *wire) refuse(sentinel error, why string) {
	if w.err == nil {
		w.err = wrap(sentinel, errRefused, why)
		w.refused(w.err)
	}
}

var errRefused = errors.New("imap: an answer past what this client reads")

// tooMuch is an answer past a bound.
func (w *wire) tooMuch(why string) { w.refuse(w.unread(), why) }

// errAstray is a structure that is none (lost), until its end is read.
var errAstray = errors.New("imap: a structure this client cannot read")

// lost is an answer that is not what go-imap would read.
func (w *wire) lost() {
	if w.lenient && w.err == nil {
		w.err = errAstray
		return
	}
	if sentinel := w.unread(); errors.Is(sentinel, provider.ErrUnreadable) {
		w.refuse(sentinel, "the server sent an answer this client cannot read")
	} else {
		w.refuse(sentinel, "the server sent a response this client cannot parse")
	}
}

// unread is what an answer that cannot be read is: one about a message, where
// it is part of what a FETCH asked for, and a connection to end anywhere else.
func (w *wire) unread() error {
	if w.about() {
		return provider.ErrUnreadable
	}
	return provider.ErrConnClosed
}

// about reports whether what is read now is about a message somebody asked for.
func (w *wire) about() bool { return w.fetch != nil && w.fetch.asked != nil }

// unasked counts this answer, as far as it was read, as one nobody asked for.
func (w *wire) unasked() { w.charge(int64(w.read - w.began)) }

// charge counts n bytes nobody asked for.
func (w *wire) charge(n int64) {
	now := time.Now()
	if !w.noiseAt.IsZero() {
		w.noise = max(0, w.noise-now.Sub(w.noiseAt).Seconds()*noiseRefill)
	}
	w.noiseAt = now
	if w.noise += float64(n); w.noise > maxNoise {
		w.refuse(provider.ErrConnClosed, "the server said more than anybody asked it for")
	}
}

// Write sends what go-imap wrote, and takes note of which command it is of: what
// the server says next is read by what it was asked.
func (w *wire) Write(p []byte) (int, error) {
	if err := w.sending(p); err != nil {
		return 0, err
	}
	return w.Conn.Write(p)
}

func (w *wire) sending(p []byte) error {
	for len(p) > 0 {
		if w.skip > 0 {
			n := min(w.skip, int64(len(p)))
			w.skip -= n
			p = p[n:]
			continue
		}
		end := bytes.IndexByte(p, '\n') + 1
		if end == 0 {
			w.line = append(w.line, p...)
			return nil
		}
		line := string(append(w.line, p[:end]...))
		if p = p[end:]; cap(w.line) > maxLine {
			w.line = nil // one long command is not kept for the ones after it
		}
		w.line = w.line[:0]
		first := !w.goes
		w.skip, w.goes = announces(line)
		if first {
			if err := w.begins(line); err != nil {
				return err
			}
		}
	}
	return nil
}

// announces is the length of the literal a line of ours ends with, if it does.
func announces(line string) (size int64, ok bool) {
	line, ok = strings.CutSuffix(line, "}\r\n")
	if !ok {
		return 0, false
	}
	line = strings.TrimSuffix(line, "+")
	size, err := strconv.ParseInt(line[strings.LastIndexByte(line, '{')+1:], 10, 64)
	return size, err == nil
}

// errPlainExpunge is what stops an EXPUNGE that names no message, which deletes
// every message of the folder that anything marked, another program's too.
// Nothing here asks for one, but go-imap makes one of a MOVE where the server
// takes back that it has MOVE (session.moveNative).
var errPlainExpunge = wrap(provider.ErrUnsupported, errors.New("imap: an EXPUNGE that names no message"),
	"this server can only delete every message marked as deleted, which this client never asks for")

// begins takes note of the command a line begins, before the server has it. A
// line that begins none is an answer to what the server asked for.
func (w *wire) begins(line string) error {
	words := strings.Fields(line)
	if len(words) < 2 || words[0][0] != 'T' {
		return nil
	}
	cmd := &asked{tag: words[0], name: strings.ToUpper(words[1])}
	if cmd.name == "UID" && len(words) > 2 {
		cmd.name = strings.ToUpper(words[2])
	} else if cmd.name == "EXPUNGE" {
		return errPlainExpunge
	}
	// Whoever asks for the next thing is done with the last.
	w.held.change(w, func(s *share) {
		s.said, s.kept = 0, 0
		switch cmd.name {
		case "SELECT", "EXAMINE":
			s.found = 0
		case "LIST":
			s.listed = 0
		}
	})
	w.mu.Lock()
	defer w.mu.Unlock()
	switch cmd.name {
	case "CAPABILITY", "LOGIN", "AUTHENTICATE", "ENABLE", "LOGOUT":
	default:
		w.opening.Store(false)
	}
	switch cmd.name {
	case "SELECT", "EXAMINE":
		w.exists = 0
	case "SEARCH":
		w.found = numbers{}
	case "LIST":
		w.strange = 0
	case "FETCH":
		cmd.body = strings.Contains(line, "[")
		cmd.headers = strings.Contains(line, "[HEADER.FIELDS")
	}
	w.asked = append(w.asked, cmd)
	return nil
}

// waiting is the first command of these names the server has not ended, or nil.
func (w *wire) waiting(names ...string) *asked {
	w.mu.Lock()
	defer w.mu.Unlock()
	for _, cmd := range w.asked {
		for _, name := range names {
			if cmd.name == name {
				return cmd
			}
		}
	}
	return nil
}

// ended takes the command of a tag off, or answers nil for one nobody sent.
func (w *wire) ended(tag string) *asked {
	w.mu.Lock()
	defer w.mu.Unlock()
	for i, cmd := range w.asked {
		if cmd.tag == tag {
			w.asked = append(w.asked[:i:i], w.asked[i+1:]...)
			return cmd
		}
	}
	return nil
}

// holds is how many messages the open folder may hold by now.
func (w *wire) holds() uint64 {
	w.mu.Lock()
	defer w.mu.Unlock()
	return min(uint64(w.exists)+arrivals, maxFolder)
}

// result is what the last SEARCH found, once the server ended it, and its
// caller's from here on.
func (w *wire) result() numbers {
	w.mu.Lock()
	defer w.mu.Unlock()
	found := w.found
	w.found = numbers{}
	return found
}

// The words of the grammar. Each fails, once and for good, on what go-imap's
// own would, and does nothing once one has.

// next reads a byte of this answer.
func (w *wire) next() byte {
	if w.err != nil {
		return 0
	}
	w.read++
	if w.opening.Load() {
		if w.read > maxOpening {
			w.refuse(provider.ErrConnClosed, "the server said more before the login than any server does")
			return 0
		}
	} else if w.read > maxAnswer && (w.read > w.said || !w.about()) {
		w.tooMuch("the server sent an answer longer than any there is")
		return 0
	}
	b, err := w.in.ReadByte()
	if err != nil {
		w.broken(err)
		return 0
	}
	return b
}

// broken is a read of the connection itself that failed, in the middle of an
// answer: said as it is, for classify to read. But for the description of a
// message that comes and comes and has no end in sight, which would be asked for
// again for good.
func (w *wire) broken(err error) {
	if errors.Is(err, io.EOF) {
		err = io.ErrUnexpectedEOF
	}
	if w.left <= 0 && w.about() && (w.fetch.asked.headers || !w.fetch.asked.body) && errors.Is(err, os.ErrDeadlineExceeded) {
		w.tooMuch("the server took longer to describe a message than any takes")
		return
	}
	w.err = err
}

// peek is the byte next will read, and 0 where there is none.
func (w *wire) peek() byte {
	if w.err != nil {
		return 0
	}
	b, err := w.in.Peek(1)
	if err != nil {
		w.broken(err)
		return 0
	}
	return b[0]
}

// accept reads want, if that is what comes.
func (w *wire) accept(want byte) bool {
	if w.peek() != want || w.err != nil {
		return false
	}
	w.next()
	switch want {
	case '(':
		w.open++
	case ')':
		w.open--
	}
	return w.err == nil
}

func (w *wire) expect(want byte) {
	if !w.accept(want) {
		w.lost()
	}
}

// emit writes s for go-imap, unless what it is part of is left out.
func (w *wire) emit(s string) {
	if w.fits(len(s)) {
		w.out = append(w.out, s...)
	}
}

func (w *wire) emitByte(b byte) {
	if w.fits(1) {
		w.out = append(w.out, b)
	}
}

func (w *wire) fits(n int) bool {
	if !w.mute && len(w.out)+n > w.limit {
		w.mute, w.over = true, true
	}
	return !w.mute
}

// blank is Decoder.SP: one space, which is none where the line ends after it,
// and which may be left out before a list.
func (w *wire) blank() bool {
	if w.accept(' ') {
		b := w.peek()
		return w.err == nil && b != '\r' && b != '\n'
	}
	return w.peek() == '('
}

// space is a blank there has to be.
func (w *wire) space() {
	if !w.blank() {
		w.lost()
	}
	w.emitByte(' ')
}

// crlf is Decoder.CRLF: the end of a line, as liberal as that one.
func (w *wire) crlf() {
	w.accept(' ')
	w.accept('\r')
	w.expect('\n')
}

// atomChar is imapwire.IsAtomChar.
func atomChar(b byte) bool {
	switch b {
	case '(', ')', '{', ' ', '%', '*', '"', '\\', ']':
		return false
	}
	return b > 0x1f && (b < 0x7f || b > 0x9f)
}

func digit(b byte) bool { return b >= '0' && b <= '9' }

// run reads the bytes valid says are part of a word, of most at most.
func (w *wire) run(valid func(byte) bool, most int) string {
	var out []byte
	for valid(w.peek()) && w.err == nil {
		if len(out) == most {
			w.tooMuch("the server sent a word longer than any there is")
			return ""
		}
		out = append(out, w.next())
	}
	return string(out)
}

// atom is Decoder.ExpectAtom, in capitals, which no name here but NIL is told
// apart by.
func (w *wire) atom() string {
	s := w.run(atomChar, maxWord)
	if s == "" {
		w.lost()
	}
	return strings.ToUpper(s)
}

// number reads digits, which go-imap reads into 32, 63 or 64 bits.
func (w *wire) number(bits int) uint64 {
	n, err := strconv.ParseUint(w.run(digit, maxWord), 10, bits)
	if err != nil {
		w.lost()
	}
	return n
}

// figure is a number go-imap is to have.
func (w *wire) figure(bits int) uint64 {
	n := w.number(bits)
	w.emit(strconv.FormatUint(n, 10))
	return n
}

// null reads the NIL where a string or a list may be, reporting whether there
// was a word there at all, which can be no other.
func (w *wire) null() bool {
	if !atomChar(w.peek()) || w.err != nil {
		return false
	}
	if w.run(atomChar, maxWord) != "NIL" {
		w.lost()
	}
	w.emit("NIL")
	return true
}

// str is Decoder.String: a quoted string, or a literal, reporting whether there
// was one. go-imap gets it in quotes whichever it was, cut past most bytes: at
// the last blank before that when there is one near, so that no id, no word and
// no name encoded for a header is left in half.
func (w *wire) str(most int) bool {
	left := int64(-1)
	switch w.peek() {
	case '"':
		w.next()
	case '{':
		left = w.literal()
	default:
		return false
	}
	w.wordLen, w.cut = 0, false
	w.emitByte('"')
	start, kept := len(w.out), 0
	for w.err == nil && left != 0 {
		b := w.next()
		if left > 0 {
			left--
		} else if b == '"' {
			break
		} else if b == '\\' {
			b = w.next()
		}
		if w.wordLen < len(w.word) {
			w.word[w.wordLen] = b
			w.wordLen++
		}
		if kept++; kept > most {
			w.cut = true
			continue
		}
		if b == '"' || b == '\\' {
			w.emitByte('\\')
		}
		w.emitByte(b)
	}
	if w.cut && !w.mute {
		tail := max(start, len(w.out)-256)
		if i := bytes.LastIndexAny(w.out[tail:], " \n"); i >= 0 {
			w.out = bytes.TrimRight(w.out[:tail+i], "\r")
		}
	}
	w.emitByte('"')
	return true
}

// is reports whether the last string was word, whatever its case.
func (w *wire) is(word string) bool { return strings.EqualFold(string(w.word[:w.wordLen]), word) }

// literal reads the length a literal begins with (Decoder.LiteralReader).
func (w *wire) literal() int64 {
	w.expect('{')
	n := w.number(63)
	w.expect('}')
	w.crlf()
	if w.err == nil && n > maxSection {
		w.tooMuch("the server announced a text longer than any there is")
	}
	return int64(n) //nolint:gosec // read in 63 bits
}

// need is a string there has to be, and nstring one that may be NIL.
func (w *wire) need(most int) {
	if !w.str(most) {
		w.lost()
	}
}

func (w *wire) nstring(most int) {
	if !w.null() {
		w.need(most)
	}
}

// astring is Decoder.ExpectAString.
func (w *wire) astring(most int) {
	if w.str(most) {
		return
	}
	s := w.run(func(b byte) bool { return atomChar(b) || b == ']' }, most)
	if s == "" {
		w.lost()
	}
	w.emit(`"` + s + `"`) // none of its characters is one a quoted string escapes
	w.wordLen = copy(w.word[:], s)
}

// list is Decoder.List, with its first parenthesis read as ExpectList has it:
// each reads one of its values.
func (w *wire) list(each func()) {
	w.expect('(')
	w.emitByte('(')
	if !w.accept(')') {
		for w.err == nil {
			each()
			if w.accept(')') {
				break
			}
			if !w.blank() {
				w.lost()
			}
		}
	}
	w.emitByte(')')
}

// apart writes the blank between two values of a list, one of them left out or
// not.
func (w *wire) apart() {
	if n := len(w.out); n > 0 && w.out[n-1] != '(' {
		w.emitByte(' ')
	}
}

// value passes over one value, whatever it is, as Decoder.DiscardValue does, and
// takes no memory for how deep it nests. A word may have more in it than an atom
// of that one's: none of it goes any further.
func (w *wire) value() {
	mute := w.mute
	w.mute = true
	for depth := 0; w.err == nil; {
		switch b := w.peek(); {
		case w.accept('('):
			depth++
		case depth > 0 && w.accept(')'):
			depth--
		case b == ' ' && depth > 0:
			w.next()
		case w.str(0):
		case anyWord(b):
			for anyWord(w.peek()) && w.err == nil {
				w.next()
			}
		default:
			w.lost()
		}
		if depth == 0 {
			break
		}
	}
	w.mute = mute
}

// away reads on to where the parentheses that are open close, whatever comes
// before that but the end of a line.
func (w *wire) away() {
	w.mute = true
	for w.open > 0 && w.err == nil {
		switch b := w.peek(); {
		case b == '\r' || b == '\n':
			w.lost()
		case w.accept('('), w.accept(')'), w.str(0):
		default:
			w.next()
		}
	}
	w.mute = false
}

func anyWord(b byte) bool {
	return b > ' ' && b != '(' && b != ')' && b != '"' && b != '{'
}
