package imap

import (
	"encoding/base64"
	"fmt"
	"mime"
	"strings"
	"testing"

	"github.com/emersion/go-message/charset"
	"golang.org/x/text/encoding"
	"golang.org/x/text/encoding/charmap"
	"golang.org/x/text/encoding/japanese"
	"golang.org/x/text/encoding/korean"
	"golang.org/x/text/encoding/simplifiedchinese"
	"golang.org/x/text/encoding/traditionalchinese"
	textunicode "golang.org/x/text/encoding/unicode"
	"golang.org/x/text/encoding/unicode/utf32"

	"github.com/thehappieco/mailie/internal/provider"
)

func TestAWordIsReadInItsCharsetAsItAlwaysWas(t *testing.T) {
	before := &mime.WordDecoder{CharsetReader: charset.Reader}
	words := newWords()
	for _, name := range []string{
		"iso-8859-1", "ISO-8859-15", "windows-1252", "cp1252", "koi8-r", "big5", "gb2312", "GBK", "gb18030", "euc-jp", "shift_jis",
		"ISO-2022-JP", "euc-kr", "ks_c_5601-1987", "utf-16", "utf-7", "macintosh", "x-utf_8j", "ansi_x3.110-1983", "tis-620",
		"ascii", "latin1", "unknown-8bit", "x", "",
	} {
		for _, said := range []string{"abc", "caf\xe9", "\xa4\xa4\xa4\xe5", "\x1b$B%F%9%H", "\xff", "\x81", "\xfe\xff\x00a", ""} {
			for range 2 { // the second is read by a decoder that read one before
				word := "x =?" + name + "?B?" + base64.StdEncoding.EncodeToString([]byte(said)) + "?= =?" + name + "?Q?=41_b?="
				want, wantErr := before.DecodeHeader(word)
				got, err := words.DecodeHeader(word)
				if got != want || (err == nil) != (wantErr == nil) {
					t.Errorf("%s of %q is %q (%v), want %q (%v)", name, said, got, err, want, wantErr)
				}
			}
		}
	}
	if encodingOf("big5") == nil || encodingOf("big5") == encoding.Nop {
		t.Error("big5 is not looked up here")
	}
}

func TestACharsetHasOneDecoderHoweverItsNameIsWritten(t *testing.T) {
	// A connection stays open for days: what it keeps of the charsets it met is
	// as much as there are charsets.
	w := &wordReader{known: map[encoding.Encoding]*encoding.Decoder{}}
	words := &mime.WordDecoder{CharsetReader: w.read}
	for _, name := range []string{"big5", "csbig5", "cn-big5", "big5-hkscs", "x-x-big5"} {
		if got, err := words.DecodeHeader("=?" + name + "?B?pKQ=?="); err != nil || got != "中" {
			t.Fatalf("%q reads %q, %v", name, got, err)
		}
	}
	if len(w.known) != 1 {
		t.Errorf("%d decoders are kept of one charset", len(w.known))
	}
}

func TestEveryCharsetThereIsCanBeKept(t *testing.T) {
	// One that could not be the key of a map would end the connection.
	w := &wordReader{known: map[encoding.Encoding]*encoding.Decoder{}}
	for _, all := range [][]encoding.Encoding{
		charmap.All, japanese.All, korean.All, simplifiedchinese.All, traditionalchinese.All, textunicode.All, utf32.All,
		{encoding.Nop, encoding.Replacement, charmap.XUserDefined},
	} {
		for _, one := range all {
			w.known[one] = one.NewDecoder()
		}
	}
	if len(w.known) < 40 {
		t.Errorf("%d charsets were kept", len(w.known))
	}
}

func TestAWordInAnotherCharsetCostsNoDecoderOfItsOwn(t *testing.T) {
	read := func(words int) uint64 {
		name := strings.TrimSpace(strings.Repeat("=?big5?B?pKQ=?= ", words))
		answer := described(2, strings.Replace(plainEnvelope, "Ana", name, 1), plainStructure, references)
		var got string
		cost := allocated(func() { got = readAll(t, answer)[2].Envelope.From[0].Name })
		if want := strings.Repeat("中", words); got != want {
			t.Errorf("a name of %d words is %.40q", words, got)
		}
		return cost
	}
	if once, twice := read(100), read(200); twice > once+100<<10 {
		t.Errorf("a name of 100 words took %d bytes of memory, and one of 200 %d", once, twice)
	}
}

func TestTheIDsOfAnEnvelopeCostLittleWhateverIsInThem(t *testing.T) {
	// No more of one is read than the longest there is.
	for what, id := range map[string]func(n int) string{
		"an id":     func(n int) string { return "<" + strings.Repeat("a", n) + "@mail.example>" },
		"words":     func(n int) string { return strings.Repeat("words ", n/6) },
		"a comment": func(n int) string { return "(" + strings.Repeat("words ", n/6) + ") <a@mail.example>" },
	} {
		read := func(n int) uint64 {
			answer := described(2, strings.NewReplacer("<a@mail.example>", id(n), "<b@mail.example>", id(n)).Replace(plainEnvelope), plainStructure, references)
			return allocated(func() { readAll(t, answer) })
		}
		if once, twice := read(2000), read(4000); twice > 3*once {
			t.Errorf("%s: 2000 bytes took %d of memory, and twice as many %d", what, once, twice)
		}
	}
}

func TestTheLongestSubjectAndTheLongestNamePromisedAreReadWhole(t *testing.T) {
	// Each character in four bytes, each byte in three, and as many words around
	// them as a line of a header lets a program write.
	encoded := func(n int) string {
		var out strings.Builder
		for n > 0 {
			some := min(n, 5)
			if n -= some; out.Len() > 0 {
				out.WriteString(" ")
			}
			fmt.Fprintf(&out, "=?utf-8?Q?%s?=", strings.Repeat("=F0=9F=98=80", some))
		}
		return out.String()
	}
	envelope := strings.NewReplacer(`"Fatura"`, `"`+encoded(provider.MaxSubjectChars)+`"`, `"Ana"`, `"`+encoded(provider.MaxNameChars)+`"`).Replace(plainEnvelope)
	got := readAll(t, described(2, envelope, plainStructure, references))[2]
	if want := strings.Repeat("\U0001F600", provider.MaxSubjectChars); got.Envelope.Subject != want {
		t.Errorf("%d bytes of the subject were read, want %d", len(got.Envelope.Subject), len(want))
	}
	if want := strings.Repeat("\U0001F600", provider.MaxNameChars); got.Envelope.From[0].Name != want {
		t.Errorf("%d bytes of the name were read, want %d", len(got.Envelope.From[0].Name), len(want))
	}
}
