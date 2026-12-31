package imap

import (
	"sync"

	"github.com/thehappieco/mailie/internal/provider"
)

// What servers may make this program hold. Every bound of a wire is one
// connection's, and whoever links mailboxes chooses how many there are, so the
// connections have one figure together too.
const (
	// maxHeldByAll is the most all of them hold: a quarter of what the daemon
	// is given on the smallest machine it is meant for. A connection that brings
	// two hundred ordinary messages holds a megabyte or two.
	maxHeldByAll = 384 << 20
	// maxListed is the most one listing of the folders may hold, which is kept
	// for as long as the mailbox syncs: some three times what the most folders
	// there may be (maxFolders) take with their figures.
	maxListed = 48 << 20
	// maxKept is about the most that stays of the messages somebody has taken
	// from a FETCH, while the rest of it comes: a batch of the engine's
	// (sync.heldBytes), or one message past it.
	maxKept = 4 << 20
	// eachWord is what a word of an answer takes beside its letters, once
	// go-imap has made what it makes of it: the most any answer was found to
	// take, for a structure of many small parts.
	eachWord = 80
	// eachNumber is what a message found by a SEARCH takes, in the two lists the
	// engine keeps of a folder at the most, and eachSpan a range of them as it
	// came.
	eachNumber = 8
	eachSpan   = 8
)

// held is what all the connections of this program hold of what their servers
// said, and which of them holds how much. Past most the connection that holds
// the most is ended, and not the one that happened to ask for more: a mailbox at
// a server that says what any does pays nothing for another's.
type held struct {
	most int64

	mu  sync.Mutex
	all int64
	by  map[*wire]*share
}

// share is one connection's.
type share struct {
	said   int64 // handed to go-imap, for this command, and not known to be taken yet
	kept   int64 // taken, of the messages this command brings
	found  int64 // by the longest SEARCH of the folder that is open
	listed int64 // the folders, until they are listed again
}

func (s *share) sum() int64 { return s.said + s.kept + s.found + s.listed }

// byAll is the program's.
var byAll = &held{most: maxHeldByAll, by: map[*wire]*share{}}

// joins begins to count a connection.
func (h *held) joins(w *wire) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.by[w] = &share{}
}

// leaves is a connection that ended. Nothing more of it is counted.
func (h *held) leaves(w *wire) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.drop(w)
}

func (h *held) drop(w *wire) {
	if s := h.by[w]; s != nil {
		h.all -= s.sum()
		delete(h.by, w)
	}
}

// change changes what a connection holds, and ends the ones that hold the most
// for as long as all of them hold too much.
func (h *held) change(w *wire, how func(*share)) {
	h.mu.Lock()
	s := h.by[w]
	if s == nil {
		h.mu.Unlock()
		return
	}
	h.all -= s.sum()
	how(s)
	h.all += s.sum()
	var over []*wire
	for h.all > h.most {
		most := w
		for other, s := range h.by {
			if h.by[most] == nil || s.sum() > h.by[most].sum() {
				most = other
			}
		}
		h.drop(most)
		over = append(over, most)
	}
	h.mu.Unlock()
	for _, most := range over {
		most.outweighed()
	}
}

// outweighed ends this connection, whoever's turn it is on: go-imap's reader
// fails with the connection, and every command with what was said here.
func (w *wire) outweighed() {
	w.refused(wrap(provider.ErrConnClosed, errRefused,
		"the mail servers together said more than this program holds, and this one the most"))
	//nolint:errcheck // what ended the connection is what gets reported
	_ = w.Close()
}

// weighs is about what go-imap makes of an answer, in bytes: its letters, and so
// much for each word and each list.
func weighs(answer []byte) int64 {
	n, quoted := len(answer), false
	for i := 0; i < len(answer); i++ {
		switch b := answer[i]; {
		case b == '"':
			quoted = !quoted
		case b == '\\' && quoted:
			i++
		case (b == ' ' || b == '(') && !quoted:
			n += eachWord
		}
	}
	return int64(n)
}
