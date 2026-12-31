package provider

import (
	"slices"
	"strings"
)

// What is kept of one message, whatever its sender wrote and however its server
// describes it. Anybody may send a message to a mailbox, and the server is the
// one its account names, so each figure is well past what an honest message
// holds and small beside what a sender can put in one. A summary is made within
// them before anything else sees it, and a row written before there were any is
// read within them (internal/store).
const (
	// MaxParts is the most MIME parts of a message: its bodies and its
	// attachments before the others, in the order of its sections.
	MaxParts = 1000
	// MaxPartDepth is how deep a section path goes. MIME nests, but nothing a
	// person receives is thirty levels deep.
	MaxPartDepth = 32
	// MaxAddresses is the most addresses of one header: what the provider that
	// lets a message go to the most people lets it.
	MaxAddresses = 2000
	// MaxAddressBytes is the most text all the addresses of a message are, names
	// and addresses: MaxAddresses of them, at some 130 bytes each.
	MaxAddressBytes = 256 << 10
	// MaxSearchedBytes is the most text of a message's senders, and of its
	// recipients, that a search looks through: five hundred people at some 60
	// bytes each. A search gathers in memory every place a word is in, so this is
	// what one message may cost it.
	MaxSearchedBytes = 32 << 10
	// MaxSubjectChars, MaxNameChars and MaxTokenChars are the most characters of
	// a subject, of the name beside an address, and of a word MIME says something
	// of a part with: its type, its encoding, its charset, its disposition.
	MaxSubjectChars = 2000
	MaxNameChars    = 256
	MaxTokenChars   = 255
	// MaxAddressChars is the most characters of each side of an address's @.
	// Past what any mail server takes (64 and 255), so that one cut here is no
	// other person's address.
	MaxAddressChars = 320
	// MaxIDBytes is the longest id there is, a line's length (RFC 5322, section
	// 2.1.1): a longer one, cut or whole, names no message.
	MaxIDBytes = 998
	// MaxIDs is the most ids of one header, the first half and the last half of
	// them: a thread is found by its beginning and by its end.
	MaxIDs = 500
)

// Cut is s, or its first most characters where it has more. Never part of one,
// and what it leaves out is not held by what it returns.
func Cut(s string, most int) string {
	if len(s) <= most {
		return s
	}
	n := 0
	for i := range s {
		if n == most {
			return strings.Clone(s[:i])
		}
		n++
	}
	return s
}

// KeepIDs is the ids of one header that are kept: none past MaxIDBytes, and of
// more than MaxIDs the first ones and the last ones, in their order.
func KeepIDs(ids []string) []string {
	out := slices.DeleteFunc(slices.Clone(ids), func(id string) bool { return id == "" || len(id) > MaxIDBytes })
	if len(out) > MaxIDs {
		out = slices.Concat(out[:MaxIDs/2], out[len(out)-MaxIDs/2:])
	}
	return out
}
