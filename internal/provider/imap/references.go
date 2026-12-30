package imap

import (
	"bufio"
	"bytes"
	"strings"
	"unicode/utf8"

	"github.com/emersion/go-message/textproto"

	"github.com/thehappieco/mailie/internal/provider"
)

// parseReferences reads the ids out of a References header block, without
// their angle brackets.
func parseReferences(raw []byte) []string {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	h, err := textproto.ReadHeader(bufio.NewReader(bytes.NewReader(raw)))
	if err != nil {
		return nil
	}
	return readIDs(h.Get("References"))
}

// maxIDsBytes is the most of one header its ids are read from, the first half
// and the last half of it: some nine hundred ids of the usual length.
const maxIDsBytes = 64 << 10

// readIDs reads the ids of a header's value, bare, in one pass over it. One the
// strict reader refuses — they exist in the wild — falls back to
// whitespace-separated tokens, because a thread with one odd id is still a
// thread.
func readIDs(value string) []string {
	if len(value) > maxIDsBytes {
		first, last := value[:maxIDsBytes/2], value[len(value)-maxIDsBytes/2:]
		// Between two ids, never in the middle of one.
		first = first[:strings.LastIndexAny(first, " \t")+1]
		last = last[strings.IndexAny(last, " \t")+1:]
		value = first + last
	}
	ids, ok := idList(value)
	if !ok {
		ids = nil
		for _, token := range strings.Fields(value) {
			ids = append(ids, strings.Clone(strings.Trim(token, "<>")))
		}
	}
	return provider.KeepIDs(ids)
}

// idList reads a list of ids as RFC 5322 (section 3.6.4) writes one: each in
// angle brackets, with blanks and comments around them. ok is false for
// anything else.
//
// It reads what go-message's MsgIDList does and refuses what that refuses, in
// one pass: what is no id is passed over and never gathered, so a header costs
// its length whatever is written in it.
func idList(s string) (ids []string, ok bool) {
	for s != "" {
		if s, ok = skipComments(s); !ok || s == "" || s[0] != '<' {
			return nil, false
		}
		s = s[1:]
		at := visible(s, atomSpecials)
		if at <= 0 || at == len(s) || s[at] != '@' {
			return nil, false
		}
		end := at + 1
		if strings.HasPrefix(s[end:], "[") {
			n := visible(s[end+1:], literalSpecials)
			if n < 0 || !strings.HasPrefix(s[end+1+n:], "]") {
				return nil, false
			}
			end += n + 2
		} else {
			n := visible(s[end:], atomSpecials)
			if n <= 0 {
				return nil, false
			}
			end += n
		}
		if end == len(s) || s[end] != '>' {
			return nil, false
		}
		ids = append(ids, strings.Clone(s[:end]))
		if s, ok = skipComments(s[end+1:]); !ok {
			return nil, false
		}
	}
	return ids, true
}

// What ends a word of an id, and the literal a domain in brackets is.
const (
	atomSpecials    = `()[];@\,<>":`
	literalSpecials = `[]\`
)

// visible is how many bytes of s, from its start, are visible characters and
// none of specials, or -1 where what ends them is no character at all.
func visible(s, specials string) int {
	for i, r := range s {
		if r == utf8.RuneError {
			if _, size := utf8.DecodeRuneInString(s[i:]); size == 1 {
				return -1
			}
		}
		if r <= ' ' || r == 0x7f || strings.ContainsRune(specials, r) {
			return i
		}
	}
	return len(s)
}

// skipComments is s past the blanks and the comments it starts with, which may
// hold others. ok is false where one never ends.
func skipComments(s string) (rest string, ok bool) {
	for {
		s = strings.TrimLeft(s, " \t")
		if s == "" || s[0] != '(' {
			return s, true
		}
		depth := 0
		i := 0
		for ; i < len(s) && (depth > 0 || i == 0); i++ {
			switch s[i] {
			case '\\':
				i++
			case '(':
				depth++
			case ')':
				depth--
			}
		}
		if depth > 0 {
			return "", false
		}
		s = s[i:]
	}
}
