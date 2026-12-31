package imap

import (
	"encoding/base64"
	"slices"
	"strings"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/emersion/go-imap/v2"

	"github.com/thehappieco/mailie/internal/provider"
)

// nextLine reads one line, or a FETCH answer as far as its first parenthesis,
// as Client.readResponse does.
func (w *wire) nextLine() {
	// A line may be as long in coming as it likes, but for the greeting, which
	// has to be there in the time a server may be silent.
	w.hurry, w.left = !w.greeted, w.patience
	if !w.greeted {
		w.left = w.pause
	}
	if _, err := w.in.Peek(1); err != nil {
		w.err = err // between two answers: a server that hangs up here cut none
		return
	}
	w.hurry = true
	if !w.opening.Load() {
		w.read = 0
	}
	w.began = w.read
	switch {
	case w.accept('+'):
		w.goAhead()
	case w.accept('*'):
		w.emit("*")
		w.space()
		w.untagged()
	default:
		w.tagged()
	}
	w.greeted = true
}

// goAhead is a server ready for the rest of a command.
func (w *wire) goAhead() {
	w.limit = maxLine
	w.emit("+")
	if w.blank() {
		w.emit(" ")
		w.words(maxLine) // a challenge, when it is not a courtesy
	}
	w.end()
}

// end is the end of a line that go-imap gets.
func (w *wire) end() {
	w.crlf()
	w.emit("\r\n")
	if w.over {
		w.tooMuch("the server sent a line longer than any there is")
	}
}

// words is Decoder.Text: a sentence, of which most bytes are handed on.
func (w *wire) words(most int) {
	for n := 0; w.err == nil; n++ {
		b := w.peek()
		if b == '\r' || b == '\n' {
			return
		}
		if w.next(); n < most && w.err == nil {
			w.emitByte(b)
		}
	}
}

// tagged is the line that ends a command.
func (w *wire) tagged() {
	tag := w.run(atomChar, maxWord)
	w.emit(tag)
	w.space()
	kind := w.atom()
	w.emit(kind)
	if w.err != nil {
		return
	}
	if kind != "OK" && kind != "NO" && kind != "BAD" || w.ended(tag) == nil {
		w.lost()
		return
	}
	w.status()
}

// untagged is everything else a server says. What nobody asked for and nothing
// here uses is read to its end and left out, at the price of the noise it is.
func (w *wire) untagged() {
	number := uint32(0)
	if digit(w.peek()) {
		number = uint32(w.figure(32)) //nolint:gosec // read in 32 bits
		w.space()
	}
	kind := w.atom()
	w.emit(kind)
	switch kind {
	case "OK", "NO", "BAD", "BYE", "PREAUTH":
		w.status()
		w.unasked()
		return
	case "CAPABILITY":
		w.capabilities()
		return
	case "ENABLED":
		w.enabling()
		return
	}
	if w.opening.Load() || number == 0 && kind == "EXPUNGE" {
		// No folder is open yet for any of it to be about; and no message is
		// number 0, though some servers say that one is gone.
		w.rest()
		return
	}
	switch kind {
	case "EXISTS", "EXPUNGE":
		w.crlf()
		w.emit("\r\n")
		w.count(kind, number)
		w.unasked()
	case "FETCH":
		if number == 0 {
			w.refuse(provider.ErrConnClosed, "the server described a message it numbered 0")
			return
		}
		w.fetchBegins()
	case "FLAGS":
		w.limit = maxLine
		w.space()
		w.flags(maxLine / 2)
		w.end()
		w.unasked()
	case "LIST":
		w.answer(w.waiting("LIST"), kind, maxFolders, w.folder)
	case "STATUS":
		w.answer(w.waiting("STATUS", "LIST"), kind, maxFolders, w.figures)
	case "SEARCH":
		w.answer(w.waiting("SEARCH"), kind, maxFolders, w.search)
	case "ESEARCH":
		w.answer(w.waiting("SEARCH"), kind, 1, w.esearch)
	case "RECENT", "ID", "NAMESPACE", "QUOTA", "QUOTAROOT", "METADATA", "MYRIGHTS", "ACL", "SORT", "THREAD":
		w.rest()
	default:
		w.lost()
	}
}

// answer reads a line a command asked for, of which there are at most most of a
// kind, or leaves out one that no command did.
func (w *wire) answer(cmd *asked, kind string, most int, read func()) {
	if cmd == nil {
		w.rest()
		return
	}
	n := &cmd.answers
	if kind == "STATUS" { // one for each folder, beside it, where a LIST asks for both
		n = &cmd.figures
	}
	if *n++; *n > most {
		w.refuse(provider.ErrConnClosed, "the server listed more than any mailbox holds")
		return
	}
	w.limit = maxLine
	read()
	if kind != "LIST" && kind != "STATUS" || w.err != nil {
		return
	}
	listed, more := int64(0), weighs(w.out)
	if kind == "STATUS" { // a few numbers beside its folder, however many words say them
		more = int64(len(w.out)) + eachFolder
	}
	w.held.change(w, func(s *share) {
		s.listed += more
		listed = s.listed
	})
	if listed > maxListed {
		w.refuse(provider.ErrConnClosed, "the server said more of the folders than any mailbox holds")
	}
}

// rest leaves this line out, whatever is left of it, and follows of it only
// what may hold the end of a line: its strings.
func (w *wire) rest() {
	w.mute = true
	for w.err == nil {
		if b := w.peek(); b == '\r' || b == '\n' {
			break
		} else if !w.str(0) {
			w.next()
		}
	}
	w.crlf()
	w.out = w.out[:0]
	w.unasked()
}

// count keeps how many messages the open folder holds.
func (w *wire) count(kind string, number uint32) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if kind == "EXISTS" {
		w.exists = number
	} else if w.exists > 0 {
		w.exists--
	}
}

// status is what follows OK, NO and the others: a code in brackets, when there
// is one, and a sentence. A code is on one line.
func (w *wire) status() {
	if !w.blank() {
		w.end()
		return
	}
	start := len(w.out)
	w.emit(" ")
	if w.accept('[') {
		code := w.run(atomChar, maxWord) // told apart by case, as go-imap does
		if code == "" {
			w.lost()
		}
		w.emit("[" + code)
		if code == "CAPABILITY" {
			names := w.names()
			w.emit(names)
			if !w.mayBeTold() {
				w.out = w.out[:start]
			}
		} else {
			for n := 0; w.err == nil && w.peek() != ']'; n++ {
				if b := w.next(); b == '\r' || b == '\n' || n == maxLine {
					w.tooMuch("the server sent a code that goes on past its line, or past any there is")
				} else {
					w.emitByte(b)
				}
			}
		}
		w.expect(']')
		if len(w.out) > start {
			w.emit("]")
		}
		if !w.blank() {
			w.end()
			return
		}
		w.emit(" ")
	}
	w.words(maxWords)
	w.end()
}

// mayBeTold reports whether what the server can do is news go-imap may have:
// before the mailbox is in use, or when it asked. A server that takes MOVE back
// later would have go-imap do the same with an EXPUNGE that names no message
// (errPlainExpunge). One that merely says again what it said is not at fault,
// so its connection stays.
func (w *wire) mayBeTold() bool {
	return !w.greeted || w.opening.Load() || w.waiting("CAPABILITY") != nil
}

// names is what a server can do, as readCapabilities reads it: words, with
// blanks between them, and nothing else.
func (w *wire) names() string {
	var out strings.Builder
	for w.err == nil {
		blanks := 0
		for w.accept(' ') {
			blanks++
		}
		if b := w.peek(); b == '\r' || b == '\n' || b == ']' {
			break
		}
		name := w.run(atomChar, maxWord)
		if name == "" || blanks == 0 {
			w.lost()
		}
		out.WriteString(" " + name)
		if out.Len() > maxCaps {
			w.tooMuch("the server says it can do more than any server does")
		}
	}
	return out.String()
}

func (w *wire) capabilities() {
	w.emit(w.names())
	w.end()
	if !w.mayBeTold() {
		w.out = w.out[:0]
		w.unasked()
	}
}

// enabling is the answer to the one ENABLE this client sends, and goes no
// further than what that asked for. Any other answers nothing this client asked,
// and is refused.
func (w *wire) enabling() {
	names := strings.Fields(strings.ToUpper(w.names()))
	if w.enabled || w.waiting("ENABLE") == nil {
		w.refuse(provider.ErrConnClosed, "the server says it enabled what nobody asked it to")
		return
	}
	w.enabled = true
	if name := string(imap.CapUTF8Accept); slices.Contains(names, name) {
		w.emit(" " + name)
	}
	w.end()
}

// folder is what LIST says of one folder (readList). What an extension adds to
// it is left out: none is asked for.
func (w *wire) folder() {
	w.space()
	w.flags(maxAttributes)
	w.space()
	w.nstring(8)
	w.space()
	named := w.named()
	if w.blank() {
		w.value()
	}
	w.end()
	if !named && w.err == nil {
		w.out = w.out[:0]
		w.mu.Lock()
		w.strange++
		w.mu.Unlock()
	}
}

// named reads the name of a folder, reporting whether go-imap can (utf7.Decode).
// The library ends the connection over one it cannot, a server that says "R&D"
// as it is written among them, and with it goes every other folder of the
// mailbox: so the line is left out instead.
func (w *wire) named() bool {
	start := len(w.out)
	w.astring(maxLine)
	if w.err != nil || w.over {
		return true
	}
	name := make([]byte, 0, len(w.out)-start)
	for i := start + 1; i < len(w.out)-1; i++ {
		if w.out[i] == '\\' {
			i++
		}
		name = append(name, w.out[i])
	}
	return readableName(string(name))
}

// readableName reports whether a folder's name is one in modified UTF-7, or in
// UTF-8, as go-imap reads both: every & begins a word in base64, which holds no
// character that needs none, and which no other follows at once, or is the word
// for itself.
func readableName(name string) bool {
	if !utf8.ValidString(name) {
		return false
	}
	encoded := false // what comes right before this was a word in base64
	for i := 0; i < len(name); i++ {
		if name[i] < 0x20 || name[i] == 0x7f {
			return false
		}
		if name[i] != '&' {
			encoded = false
			continue
		}
		word, _, ended := strings.Cut(name[i+1:], "-")
		if !ended || word != "" && (encoded || !readableWord(word)) {
			return false
		}
		encoded = word != ""
		i += len(word) + 1
	}
	return true
}

var folderWords = base64.NewEncoding("ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+,").WithPadding(base64.NoPadding)

// readableWord is the same for a word in base64: UTF-16, in whole characters.
func readableWord(word string) bool {
	if strings.ContainsAny(word, "\r\n") { // which base64 passes over
		return false
	}
	b, err := folderWords.DecodeString(word)
	if err != nil || len(b) == 0 || len(b)%2 != 0 {
		return false
	}
	for ; len(b) > 0; b = b[2:] {
		r := rune(b[0])<<8 | rune(b[1])
		if utf16.IsSurrogate(r) {
			if b = b[2:]; len(b) == 0 || utf16.DecodeRune(r, rune(b[0])<<8|rune(b[1])) == utf8.RuneError {
				return false
			}
		} else if r >= 0x20 && r < 0x7f {
			return false
		}
	}
	return true
}

// leftOut is how many folders of the last LIST have a name go-imap cannot read.
func (w *wire) leftOut() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.strange
}

// figures is what STATUS says of one folder (readStatus).
func (w *wire) figures() {
	w.space()
	named := w.named()
	w.space()
	w.list(func() {
		name := w.atom()
		if !slices.Contains([]string{"MESSAGES", "UIDNEXT", "UIDVALIDITY", "UNSEEN", "HIGHESTMODSEQ"}, name) {
			if !w.blank() {
				w.lost()
			}
			w.value()
			return
		}
		w.apart()
		w.emit(name)
		w.space()
		if name == "HIGHESTMODSEQ" {
			w.figure(64)
		} else {
			w.figure(32)
		}
	})
	w.end()
	if !named && w.err == nil {
		w.out = w.out[:0] // its folder was left out too
	}
}

// flags is a list of them (internal.ExpectFlagList), the first ones where they
// are more than most bytes.
func (w *wire) flags(most int) {
	w.list(func() {
		w.blank() // some servers begin the list with one
		var flag []byte
		if w.accept('\\') {
			flag = append(flag, '\\')
		}
		if len(flag) > 0 && w.accept('*') {
			flag = append(flag, '*')
		} else {
			if !atomChar(w.peek()) {
				w.lost()
			}
			for atomChar(w.peek()) && w.err == nil {
				if b := w.next(); len(flag) <= most {
					flag = append(flag, b)
				}
			}
		}
		if most -= len(flag) + 1; most >= 0 {
			w.apart()
			w.emit(string(flag))
		}
	})
}

// search is the numbers SEARCH found (handleSearch), which go-imap never has.
// They are counted as they come, before any range is written out, and asked for
// once the command is over (result). A server may say them in several lines.
func (w *wire) search() {
	w.mu.Lock()
	found := w.found // of the lines before this one
	w.mu.Unlock()
	found.most = w.holds()
	for w.err == nil && w.blank() {
		if w.peek() == '(' { // the highest MODSEQ of them
			w.value()
			break
		}
		n := uint32(w.number(32)) //nolint:gosec // read in 32 bits
		w.add(&found, n, n)
	}
	w.crlf()
	w.finds(found)
	w.out = w.out[:0]
}

// esearch is the same, in ranges, and how many there are (readESearchResponse).
func (w *wire) esearch() {
	found := numbers{most: w.holds()}
	if !w.blank() {
		w.lost()
	}
	mine := true
	if w.accept('(') { // the command it answers
		if w.atom() != "TAG" || !w.blank() {
			w.lost()
		}
		w.astring(maxWord)
		w.expect(')')
		cmd := w.waiting("SEARCH")
		mine = cmd != nil && (w.wordLen == 0 || w.is(cmd.tag))
	}
	uid := false
	for first := true; w.err == nil && w.blank(); first = false {
		name := w.atom()
		if first && name == "UID" {
			uid = true
			continue
		}
		if !w.blank() {
			w.lost()
		}
		switch name {
		case "COUNT":
			found.count = uint32(w.number(32)) //nolint:gosec // read in 32 bits
		case "ALL":
			// Numbers that are no UIDs are none this client asked for, and
			// would be read as a folder with nothing in it.
			if !uid {
				w.refuse(provider.ErrConnClosed, "the server found messages by a number that is no UID")
			}
			found.spans, found.have = nil, 0
			w.ranges(&found)
		default:
			w.value()
		}
	}
	w.crlf()
	if mine {
		w.finds(found)
	}
	w.out = w.out[:0]
}

// ranges reads a set of numbers as it comes.
func (w *wire) ranges(to *numbers) {
	for w.err == nil {
		lo := uint32(w.number(32)) //nolint:gosec // read in 32 bits
		hi := lo
		if w.accept(':') {
			hi = uint32(w.number(32)) //nolint:gosec // read in 32 bits
		}
		w.add(to, min(lo, hi), max(lo, hi))
		if !w.accept(',') {
			return
		}
	}
}

func (w *wire) add(to *numbers, lo, hi uint32) {
	if w.err == nil && !to.add(lo, hi) {
		w.refuse(provider.ErrConnClosed, "the server found more messages than the folder holds")
	}
	if len(to.spans)%1024 == 0 {
		w.weighFound(to)
	}
}

// weighFound counts what a SEARCH found so far.
func (w *wire) weighFound(found *numbers) {
	n := int64(cap(found.spans))*eachSpan + int64(min(found.have, maxFolder))*eachNumber //nolint:gosec // no more than maxFolder
	w.held.change(w, func(s *share) { s.found = max(s.found, n) })
}

// finds keeps what a SEARCH found, for result.
func (w *wire) finds(found numbers) {
	if w.err != nil {
		return
	}
	w.weighFound(&found)
	w.mu.Lock()
	defer w.mu.Unlock()
	w.found = found
}
