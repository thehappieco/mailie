package imap

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/thehappieco/mailie/internal/provider"
)

func TestAMessageWhoseStructureCannotBeReadIsReadWithoutIt(t *testing.T) {
	// A message is nobody's but its sender's, and a structure this client cannot
	// follow no reason to lose it, let alone the ones beside it: whatever is
	// wrong with it, everything else of the message is read.
	for name, structure := range map[string]string{
		"a word for a number":              `("TEXT" "PLAIN" NIL NIL NIL "7BIT" 24 one)`,
		"a list for a number":              `(("TEXT" "PLAIN" NIL NIL NIL "7BIT" (24) 1) "MIXED")`,
		"a part with nothing in it":        `(() "MIXED")`,
		"nothing at all":                   `()`,
		"no list":                          `NIL`,
		"a type that is no string":         `(NIL "PLAIN" NIL NIL NIL "7BIT" 24 1)`,
		"a subtype that is none":           `("TEXT" NIL NIL NIL NIL "7BIT" 24 1)`,
		"a parameter with a list for one":  `("TEXT" "PLAIN" ("NAME" ("a" "b)" "c\")")) NIL NIL "7BIT" 24 1)`,
		"parentheses in what comes before": `(("A" "B" ("NAME" "((((") NIL {3}` + "\r\n))(" + ` "7BIT" 1) ("A" "B" NIL NIL NIL "7BIT" x (((1) 2) 3)) "MIXED")`,
		"a number that is too large":       `("A" "B" NIL NIL NIL "7BIT" 99999999999999999999)`,
	} {
		t.Run(name, func(t *testing.T) {
			got := readAll(t, described(1, plainEnvelope, plainStructure, references)+
				described(2, plainEnvelope, structure, references)+
				described(3, plainEnvelope, plainStructure, references))
			if len(got) != 3 || len(got[1].Parts) != 1 || len(got[3].Parts) != 1 {
				t.Fatalf("the messages beside it: %+v", got)
			}
			if got[2].Envelope.Subject != "Fatura" || got[2].Size != 4321 || len(got[2].References) == 0 || len(got[2].Parts) != 0 {
				t.Errorf("it is %+v", got[2])
			}
		})
	}
}

func TestAMessageInAMessageIsAnAttachmentHoweverItIsDescribed(t *testing.T) {
	const (
		before = `(("TEXT" "PLAIN" NIL NIL NIL "7BIT" 24 1)("MESSAGE" `
		named  = ` NIL ("ATTACHMENT" ("FILENAME" "carta.eml")) NIL NIL) "MIXED")`
	)
	for name, inner := range map[string]string{
		"whole":               `"RFC822" NIL NIL NIL "7BIT" 30 ` + plainEnvelope + ` ` + plainStructure + ` 4`,
		"with nothing in it":  `"GLOBAL" NIL NIL NIL "7BIT" 30`,
		"without its lines":   `"RFC822" NIL NIL NIL "7BIT" 30 ` + plainEnvelope + ` ` + plainStructure,
		"with an odd one":     `"RFC822" NIL NIL NIL "7BIT" 30 (NIL (1 "x")) (() ("a" . b)) 4`,
		"with deep ones":      `"RFC822" NIL NIL NIL "7BIT" 30 ` + plainEnvelope + ` ` + nested(300) + ` 4`,
		"with names for most": `"RFC822" NIL NIL NIL "7BIT" 30 ` + strings.Replace(plainEnvelope, `"Ana"`, `"`+strings.Repeat("n", 3<<20)+`"`, 1) + ` ` + plainStructure + ` 4`,
	} {
		t.Run(name, func(t *testing.T) {
			got := readAll(t, described(2, plainEnvelope, before+inner+named, references))
			parts := got[2].Parts
			if len(parts) != 2 || parts[0].MIMEType != "text/plain" || !strings.HasPrefix(parts[1].MIMEType, "message/") {
				t.Fatalf("its parts are %+v", parts)
			}
			if p := parts[1]; !p.IsAttachment || p.Filename != "carta.eml" || p.Size != 30 || !slices.Equal(p.Path, []int{2}) {
				t.Errorf("the message inside is %+v", p)
			}
		})
	}
}

func TestAParameterWithoutANameIsLeftOutAndTheOthersKeepTheirs(t *testing.T) {
	for params, want := range map[string]string{
		`("" "x" "charset" "us-ascii")`:               "us-ascii",
		`("charset" "utf-8" "" "x")`:                  "utf-8",
		`("charset" "utf-8" "x" "")`:                  "utf-8",
		`("charset" "utf-8" "name")`:                  "utf-8",
		`("")`:                                        "",
		`({0}` + "\r\n" + ` "charset" "charset" "a")`: "a",
	} {
		got := readAll(t, described(2, plainEnvelope, `("TEXT" "PLAIN" `+params+` NIL NIL "7BIT" 24 1)`, references))
		if len(got[2].Parts) != 1 || got[2].Parts[0].Params["charset"] != want {
			t.Errorf("%s: the parts are %+v, want the charset %q", params, got[2].Parts, want)
		}
	}
}

// tensOfMegabytes is for a test in which one goroutine reads as many, a byte at
// a time. That takes a second, and minutes under the race detector, which has
// nothing to say of it: the integration tier runs every test without it.
func tensOfMegabytes(t *testing.T) {
	t.Helper()
	if underRace || testing.Short() {
		t.Skip("tens of megabytes, a byte at a time")
	}
}

func TestADescriptionLongerThanAnyIsReadWhereMostOfItIsLeftOut(t *testing.T) {
	// A large mail with many others in it may take its server several times its
	// size to describe. Nearly none of that is kept, and the mail beside it is
	// read.
	tensOfMegabytes(t)
	inner := `("MESSAGE" "RFC822" NIL NIL NIL "7BIT" 30 (NIL NIL ((` + `"` + strings.Repeat("n", 60<<10) + `" NIL "a" "b")) NIL NIL NIL NIL NIL NIL NIL) ` + plainStructure + ` 4)`
	structure := "(" + strings.Repeat(inner, 1000) + ` "MIXED")`
	if len(structure) < 2*maxAnswer-(8<<20) {
		t.Fatalf("it takes %d bytes", len(structure))
	}
	got := readAll(t, described(1, plainEnvelope, plainStructure, references)+
		described(2, plainEnvelope, structure, references)+
		described(3, plainEnvelope, plainStructure, references))
	if len(got) != 3 || len(got[2].Parts) != provider.MaxParts || len(got[3].Parts) != 1 {
		t.Errorf("%d messages were read, the long one with %d parts", len(got), len(got[2].Parts))
	}
}

func TestAnAnswerOfWhichMoreIsKeptThanThereIsEndsTheConnection(t *testing.T) {
	// What go-imap gets of one message has the bound the whole answer had.
	tensOfMegabytes(t)
	envelope := strings.Replace(plainEnvelope, "Fatura", strings.Repeat("s", 30<<10), 1)
	said := "* 2 FETCH (UID 2" + strings.Repeat(" ENVELOPE "+envelope+" BODYSTRUCTURE "+"("+strings.Repeat(plainStructure, 11_000)+` "MIXED")`, 90) + ")\r\n"
	sess := says(100, "UID FETCH", said).open(t, provider.RoleSync)
	err := sess.FetchSummaries(t.Context(), uidsUpTo(100), 0, func(provider.Summary) error { return nil })
	if !errors.Is(err, provider.ErrUnreadable) {
		t.Errorf("the FETCH answered %v", err)
	}
}
