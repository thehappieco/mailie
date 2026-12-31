package imap

import (
	"errors"
	"strconv"
	"strings"
)

// What a message is described in. Anybody may send one to an honest server,
// which then says of it whatever its sender wrote: so what is past a bound here
// is left out of what go-imap gets, and never ends the connection, or a
// message would hold back all the mail beside it. The rest of the answer goes
// on as it came.
const (
	// maxDepth is how deep the parts of a message are followed. Dovecot nests
	// its answer 102 deep at most.
	maxDepth = 200
	// maxParts is the most parts of a message, what holds them included.
	// Dovecot describes ten thousand.
	maxParts = 12_000
	// maxStructure is the longest description of the parts of a message.
	// Dovecot's longest is 740 kilobytes.
	maxStructure = 1 << 20
	// maxString is how much is kept of a string: a name, a file's, encoded for a
	// header in the longest way there is, for as much as is kept of one decoded
	// (provider.MaxNameChars).
	maxString = 4 << 10
	// maxSubject is the same for a subject (provider.MaxSubjectChars).
	maxSubject = 32 << 10
	// maxIDs is the same for the header that names the message answered, and
	// for a message's own id, so that reading one costs little.
	maxIDs = 2 << 10
	// maxReferences is the same for the References of a message: some nine
	// hundred ids of the usual length.
	maxReferences = 64 << 10
	// maxPeople is the most addresses of one header, and maxEnvelope about the
	// most bytes of all of them. Exchange lets a message go to a thousand.
	maxPeople   = 2000
	maxEnvelope = 1 << 20
	// maxFlags is the most bytes of the flags of one message. A server that
	// limits them takes some hundred at most.
	maxFlags = 8 << 10
	// maxItems is the most that is said of a message at once. We ask for ten
	// things at most.
	maxItems = 1000
	// maxAhead is how much of what is said of messages go-imap reads before
	// somebody takes it, the last message whole. It would go on for more than a
	// hundred of them, and what it makes of a structure is twenty times as large.
	maxAhead = 64 << 10
	// maxMoved bounds what numbers out of order cost the library, which keeps
	// them in one list in order.
	maxMoved = 200_000_000
)

// fetchReply is the FETCH answer being read: what a server says of one message,
// in as many items as it likes. go-imap gets them one at a time.
type fetchReply struct {
	// asked is the command it answers, nil for one that only says what changed.
	asked *asked
	items int
	kept  int
	bytes int // handed to go-imap
	// The parts and the envelope were said. go-imap holds up to thirty-two items
	// of one message before anybody sees the first, so once is all it gets.
	structure, envelope bool
}

// fetchBegins is the beginning of one (Client.handleFetch).
func (w *wire) fetchBegins() {
	reply := &fetchReply{asked: w.waiting("FETCH", "STORE")}
	if reply.asked != nil {
		// No more of them than there are messages: the rest is noise.
		if reply.asked.answers++; uint64(reply.asked.answers) > w.holds() { //nolint:gosec // a count
			reply.asked = nil
		}
	}
	w.fetch = reply
	w.space()
	w.expect('(')
	w.emit("(")
	if w.accept(')') {
		w.fetchEnds()
	}
}

// fetchNext is the next item of it, or its end.
func (w *wire) fetchNext() {
	f := w.fetch
	if f.items++; f.items > maxItems {
		w.tooMuch("the server says more things of a message than there are")
		return
	}
	if f.items > 1 {
		if w.accept(')') {
			w.fetchEnds()
			return
		}
		if !w.blank() {
			w.lost()
		}
	}
	if f.kept > 0 {
		w.emit(" ")
	}
	before := w.read
	switch kept := w.fetchItem(); {
	case w.err != nil:
	case kept && !w.over:
		f.kept++
		if f.bytes += len(w.out); f.bytes > maxAnswer {
			w.tooMuch("the server says more of a message than there is")
		}
		n := weighs(w.out)
		w.held.change(w, func(s *share) { s.said += n })
	default:
		w.out = w.out[:0]
	}
	if f.asked == nil {
		w.charge(int64(w.read - before))
	}
}

func (w *wire) fetchEnds() {
	if w.ahead += w.fetch.bytes; w.ahead > maxAhead {
		// A body section of no length, which nobody asked for and everybody
		// passes over: go-imap reads nothing after one until somebody has.
		w.emit(" BODY[HEADER.FIELDS (X)] {0}\r\n")
		w.ahead, w.stopped = 0, true
	}
	w.emit(")")
	w.end()
	w.fetch = nil
}

// fetchItem reads one item, reporting whether go-imap is to have it. What it
// does not know is lost, as it is there.
func (w *wire) fetchItem() bool {
	name := strings.ToUpper(w.run(func(b byte) bool { return b != '[' && atomChar(b) }, maxWord))
	w.emit(name)
	if name == "BODY" && w.accept('[') {
		return w.section()
	}
	w.space()
	asked := w.fetch.asked
	switch name {
	case "FLAGS":
		w.flags(maxFlags)
	case "UID":
		if uid := uint32(w.figure(32)); uid == 0 { //nolint:gosec // read in 32 bits
			w.tooMuch("the server described a message it numbered 0")
		} else if asked != nil {
			w.inOrder(asked, uid)
		}
	case "RFC822.SIZE":
		w.figure(63)
	case "MODSEQ":
		w.expect('(')
		w.emit("(")
		w.figure(64)
		w.expect(')')
		w.emit(")")
	case "INTERNALDATE":
		w.need(maxIDs)
	case "ENVELOPE":
		w.envelope()
		first := !w.fetch.envelope
		w.fetch.envelope = true
		return asked != nil && first
	case "BODY", "BODYSTRUCTURE":
		w.structure()
		first := !w.fetch.structure
		w.fetch.structure = true
		return asked != nil && first
	default:
		w.lost()
	}
	return true
}

// inOrder counts what a number that comes before the last one costs.
func (w *wire) inOrder(cmd *asked, uid uint32) {
	if uid < cmd.lastUID {
		if cmd.moved += cmd.answers; cmd.moved > maxMoved {
			w.tooMuch("the server answered for the messages of a large folder out of order")
		}
	}
	cmd.lastUID = uid
}

// section is a body section (readSectionSpec), and what is in it: handed on as
// it comes when it was asked for, and passed over when it was not.
func (w *wire) section() bool {
	w.emit("[")
	name := w.run(atomChar, maxWord)
	w.emit(name)
	name = strings.ToUpper(name)
	headers := strings.HasSuffix(name, "HEADER.FIELDS") || strings.HasSuffix(name, "HEADER.FIELDS.NOT")
	if headers {
		w.limit = maxLine
		w.space()
		w.list(func() { w.apart(); w.astring(maxLine) })
	}
	w.expect(']')
	w.emit("]")
	if w.accept('<') {
		w.emit("<")
		w.figure(32)
		w.expect('>')
		w.emit(">")
	}
	w.space()
	if w.over {
		w.tooMuch("the server named a body section at more length than there is")
	}
	w.limit, w.left = maxAnswer, w.patience
	if w.null() {
		return true
	}
	asked := w.fetch.asked
	switch wanted := asked != nil && asked.body && (headers || !asked.headers); {
	case !wanted:
		w.pass()
		return false
	case headers:
		// Read here to its end, and cut with the end a header has.
		if w.need(maxReferences); w.cut && w.err == nil {
			w.out = append(w.out[:len(w.out)-1], "\r\n\r\n\""...)
		}
	case w.peek() == '{':
		w.through = w.literal()
		w.emit("{" + strconv.FormatInt(w.through, 10) + "}\r\n")
		if name == "HEADER" { // read whole, in a buffer that doubles, where the others go to a file
			n := 2 * min(w.through, maxHeader)
			w.held.change(w, func(s *share) { s.said += n })
		}
	default:
		if w.need(maxStructure); w.cut {
			w.tooMuch("the server sent a text in quotes longer than any there is")
		}
	}
	return true
}

// pass reads past a string nobody asked for.
func (w *wire) pass() {
	if w.peek() != '{' {
		w.need(0)
		return
	}
	n := w.literal()
	w.charge(n)
	for n > 0 && w.err == nil {
		read, err := w.in.Discard(int(min(n, maxNoise)))
		if n -= int64(read); err != nil {
			w.broken(err)
		}
	}
}

// envelope is readEnvelope.
func (w *wire) envelope() {
	start := len(w.out)
	w.expect('(')
	w.emit("(")
	w.nstring(maxIDs) // the date
	w.space()
	w.nstring(maxSubject)
	w.space()
	for range 6 { // from, sender, reply-to, to, cc, bcc
		w.people(start + maxEnvelope)
		w.space()
	}
	w.nstring(maxIDs)
	w.space()
	w.nstring(maxIDs)
	w.expect(')')
	w.emit(")")
}

// people is readAddressList: the first of them, as many as there may be.
func (w *wire) people(most int) {
	if w.null() {
		return
	}
	n := 0
	w.list(func() {
		mute := w.mute
		if n++; n > maxPeople || len(w.out) > most {
			w.mute = true
		}
		w.apart()
		w.expect('(')
		w.emit("(")
		for i := range 4 { // the name, a route nobody uses, and both sides of the @
			if i > 0 {
				w.space()
			}
			w.nstring(maxString)
		}
		w.expect(')')
		w.emit(")")
		w.mute = mute || w.over
	})
}

// structure is the description of the parts of a message. A server describes what
// a sender wrote, and does not always do it in the words of the grammar: what
// cannot be read as one is read to its end, and left out as what is past a bound
// is, with the message there without it.
func (w *wire) structure() {
	w.nodes, w.open, w.limit = 0, 0, len(w.out)+maxStructure
	if w.peek() != '(' {
		w.over = true
		w.value()
		return
	}
	w.lenient = true
	w.body(1)
	w.lenient = false
	if errors.Is(w.err, errAstray) {
		w.err, w.over = nil, true
		w.away()
	}
}

// body is readBody: a part, and every part in it. Past a bound the rest of the
// structure is followed by the same grammar and none of it is kept, but for
// what is too deep, which is passed over as any value is; and go-imap is told
// of no structure at all. A message without one is what nothing honest
// describes, so there is nothing a sender could write to look like it.
func (w *wire) body(depth int) {
	if w.nodes++; w.nodes > maxParts || depth > maxDepth {
		w.mute, w.over = true, true
	}
	if depth > maxDepth {
		if w.peek() != '(' {
			w.lost()
		}
		w.value()
		return
	}
	w.expect('(')
	w.emit("(")
	if w.str(maxString) {
		w.single()
	} else {
		w.several(depth)
	}
	for w.blank() && w.err == nil {
		w.value() // what a later extension adds, which nobody reads
	}
	w.expect(')')
	w.emit(")")
}

// single is readBodyType1part: a part that is no multipart, past its type.
func (w *wire) single() {
	isText, isMessage := w.is("text"), w.is("message")
	w.space()
	w.need(maxString)
	isMessage = isMessage && (w.is("rfc822") || w.is("global"))
	w.space()
	w.params()
	for range 3 { // its id, its description, its encoding
		w.space()
		w.nstring(maxString)
	}
	w.space()
	if w.accept('-') { // a size some servers have as -1 (ExpectBodyFldOctets)
		w.expect('1')
		w.emit("-1")
	} else {
		w.figure(32)
	}
	if !w.blank() {
		return
	}
	w.emit(" ")
	if isMessage {
		w.attached()
	}
	if isMessage || isText {
		if digit(w.peek()) {
			w.figure(63) // its lines
			if !w.blank() {
				return
			}
			w.emit(" ")
		} else {
			w.emit("0 ")
		}
	}
	w.nstring(maxString) // its MD5
	w.extended()
}

// attached is what a server says of the message inside a part: who it is from,
// and its own parts. Nobody here reads any of it, since a message that came in
// another is read as one when somebody asks for it, so go-imap gets the least it
// takes for one. Not every server says either.
func (w *wire) attached() {
	w.emit(`(NIL NIL NIL NIL NIL NIL NIL NIL NIL NIL) ("TEXT" "PLAIN" NIL NIL NIL "7BIT" 0 0) `)
	for range 2 {
		if w.peek() == '(' {
			w.value()
			if !w.blank() {
				w.lost()
			}
		}
	}
}

// several is readBodyTypeMpart: a multipart, from its first part.
func (w *wire) several(depth int) {
	for w.err == nil {
		w.body(depth + 1)
		if b := w.blankThen(); b == '"' || b == '{' {
			w.emit(" ")
			w.need(maxString)
			break
		}
	}
	if w.blank() {
		w.emit(" ")
		w.params()
		w.extended()
	}
}

// blankThen is the byte after a blank, and 0 where there is none.
func (w *wire) blankThen() byte {
	if !w.blank() {
		return 0
	}
	return w.peek()
}

// extended is what a server may say at the end of a part (readBodyExt1part,
// readBodyExtMpart): its disposition, its language, where it is.
func (w *wire) extended() {
	for _, each := range []func(){w.disposition, w.language, func() { w.nstring(maxString) }} {
		if !w.blank() {
			return
		}
		w.emit(" ")
		each()
	}
}

// params is readBodyFldParam: names, each with its value. A server may give one
// without a name: it is left out with its value, and so is a name without a
// value, since go-imap would take the one for the other.
func (w *wire) params() {
	if w.null() {
		return
	}
	w.list(func() {
		start := len(w.out)
		w.apart()
		w.need(maxString)
		named := w.wordLen > 0
		if w.peek() == ')' {
			named = false
		} else {
			w.space()
			w.need(maxString)
		}
		if !named {
			w.out = w.out[:start]
		}
	})
}

// disposition is readBodyFldDsp.
func (w *wire) disposition() {
	if w.null() {
		return
	}
	w.expect('(')
	w.emit("(")
	w.need(maxString)
	w.space()
	w.params()
	w.expect(')')
	w.emit(")")
}

// language is readBodyFldLang.
func (w *wire) language() {
	if w.peek() == '(' {
		w.list(func() { w.apart(); w.need(maxString) })
	} else {
		w.nstring(maxString)
	}
}
