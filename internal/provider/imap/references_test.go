package imap

import (
	"fmt"
	"math"
	"runtime"
	"slices"
	"strings"
	"testing"

	gomail "github.com/emersion/go-message/mail"

	"github.com/thehappieco/mailie/internal/provider"
)

func TestAMalformedReferencesHeaderStillYieldsItsIDs(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want []string
	}{
		{"References: <a@x> <b@x>\r\n\r\n", []string{"a@x", "b@x"}},
		{"References: <a@x>\r\n\t<b@x>\r\n\r\n", []string{"a@x", "b@x"}},
		// Not an id list the RFC recognises; still a thread.
		{"References: a@x <b@x\r\n\r\n", []string{"a@x", "b@x"}},
		{"\r\n", nil},
		{"", nil},
	} {
		if got := parseReferences([]byte(tc.raw)); !slices.Equal(got, tc.want) {
			t.Errorf("parseReferences(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}
}

// libraryIDs is what the References of a header block used to be read as:
// go-message's list of ids, and the words of one it refuses.
func libraryIDs(value string) []string {
	var h gomail.Header
	h.Set("References", value)
	ids, err := h.MsgIDList("References")
	if err != nil {
		ids = nil
		for _, token := range strings.Fields(value) {
			if id := strings.Trim(token, "<>"); id != "" {
				ids = append(ids, id)
			}
		}
	}
	return ids
}

// idHeaders are lists of ids as mail has them, and as it should not.
var idHeaders = []string{
	"<a@x>",
	"<CAF+x=9Zq_4g.k-1@mail.gmail.com> <VI1PR04MB5678A1B2C3D4E5F6@VI1PR04MB5678.eurprd04.prod.outlook.com>",
	"<a@x><b@x>", " \t<a@x> \t <b@x> ", "<a@x> <a@x>",
	"<20260101120000.12345@[192.0.2.1]> <x@[IPv6:2001:db8::1]>", "<x@[]>",
	"(from the list) <a@x> (a (nested) one \\) and more) (two) <b@x> (last)",
	"<a@x> (never ended", "(never ended <a@x>", "(a) b (c)", "<a@x> \\", "(\\", "(a\\)", "()", "(()",
	"<jörg@exämple.de> <a@x>", "<a@x> <b\xff@x>", "<\xff@x>", "<a@[\xff]>", "\xff",
	"a@x <b@x", "<a@x>, <b@x>", "<a b@x>", "<a@x y>", "<a@x> garbage", "\"<a@x>\"", "Your message of Monday <a@x>",
	"<>", "<@>", "<a@>", "<@x>", "<a>", "<a@x@y>", "<a@[x>", "<a@x]>", "<\"quoted text\"@x>", "<a:b@x>",
	"<a@x>\r\n <b@x>", "<a\x00@x>", "<a\x7f@x>", "", " ", "\t", ">", "<",
	"<.a..b.@.x.> <!#$%&'*+-/=?^_`{|}~@x>",
}

func TestTheIDsOfEveryHonestHeaderAreReadAsTheyWere(t *testing.T) {
	for _, value := range idHeaders {
		if got, want := readIDs(value), libraryIDs(value); !slices.Equal(got, want) {
			t.Errorf("%q\n got %q\nwant %q", value, got, want)
		}
	}
	// As long a thread as one that never ends honestly is.
	var thread []string
	for i := range provider.MaxIDs {
		thread = append(thread, fmt.Sprintf("CAF+x=9Zq_4g.k-%024d@mail.gmail.com", i))
	}
	raw := "References: <" + strings.Join(thread, ">\r\n <") + ">\r\n\r\n"
	if got := parseReferences([]byte(raw)); !slices.Equal(got, thread) {
		t.Errorf("a thread of %d messages has %d", len(thread), len(got))
	}
}

func FuzzTheIDsAreReadAsTheLibraryReadsThem(f *testing.F) {
	for _, value := range idHeaders {
		f.Add(value)
	}
	f.Fuzz(func(t *testing.T, value string) {
		if len(value) > provider.MaxIDBytes {
			t.Skip("past what is kept")
		}
		var h gomail.Header
		h.Set("References", value)
		want, err := h.MsgIDList("References")
		got, ok := idList(value)
		if ok != (err == nil) || ok && !slices.Equal(got, want) {
			t.Fatalf("%q\n got %q, %v\nwant %q, %v", value, got, ok, want, err)
		}
		if got, want := readIDs(value), libraryIDs(value); !slices.Equal(got, want) {
			t.Fatalf("%q\n got %q\nwant %q", value, got, want)
		}
	})
}

func TestTheReferencesOfAThreadKeepItsBeginningAndItsEnd(t *testing.T) {
	var ids []string
	for i := range 20_000 {
		ids = append(ids, fmt.Sprintf("%d@example.com", i))
	}
	got := parseReferences([]byte("References: <" + strings.Join(ids, "> <") + ">\r\n\r\n"))
	half := provider.MaxIDs / 2
	if len(got) != provider.MaxIDs || !slices.Equal(got[:half], ids[:half]) || !slices.Equal(got[half:], ids[len(ids)-half:]) {
		t.Errorf("of %d ids, %d were kept, from %q to %q", len(ids), len(got), got[0], got[len(got)-1])
	}
}

// allocated is how many bytes f allocates, by the least of a few times: what
// else the process does is counted too.
func allocated(f func()) uint64 {
	least := uint64(math.MaxUint64)
	for range 10 {
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		f()
		runtime.ReadMemStats(&after)
		least = min(least, after.TotalAlloc-before.TotalAlloc)
	}
	return least
}

func TestTheIDsCostNoMoreThanTheLengthOfTheirHeader(t *testing.T) {
	for what, between := range map[string]func(n int) string{
		"ids":       func(n int) string { return strings.Repeat("<a@x> ", n/6) },
		"words":     func(n int) string { return strings.Repeat("words ", n/6) },
		"a comment": func(n int) string { return "(" + strings.Repeat("words ", n/6) + ") " },
	} {
		read := func(n int) uint64 {
			raw := []byte("References: <first@x> " + between(n) + "<last@x>\r\n\r\n")
			var got []string
			cost := allocated(func() { got = parseReferences(raw) })
			if len(got) < 2 || got[0] != "first@x" || got[len(got)-1] != "last@x" {
				t.Errorf("%s: the ids around it are %q", what, got)
			}
			return cost
		}
		if once, twice := read(2000), read(4000); twice > 3*once {
			t.Errorf("%s: a header took %d bytes of memory, and one twice as long %d", what, once, twice)
		}
	}
}
