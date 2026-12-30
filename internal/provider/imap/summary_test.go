package imap

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"

	"github.com/thehappieco/mailie/internal/provider"
)

// people is n addresses, each with some 100 characters of text.
func people(n int) []imap.Address {
	out := make([]imap.Address, 0, n)
	for i := range n {
		out = append(out, imap.Address{
			Name:    fmt.Sprintf("Maria Aparecida da Conceição dos Santos %05d", i),
			Mailbox: fmt.Sprintf("maria.aparecida.da.conceicao.%05d", i), Host: "department.example.com",
		})
	}
	return out
}

func TestAMessageKeepsNoMoreOfAnyOfItsTextsThanItsBound(t *testing.T) {
	long := strings.Repeat("ã", 500_000)
	id := strings.Repeat("a", provider.MaxIDBytes-2)
	s := summaryFrom(&imapclient.FetchMessageBuffer{Envelope: &imap.Envelope{
		Subject:   long,
		From:      []imap.Address{{Name: long, Mailbox: long, Host: long}},
		To:        slices.Concat(people(1500), people(100_000)),
		Cc:        people(100_000),
		Bcc:       people(100_000),
		InReplyTo: []string{"first@example.com", strings.Repeat("b", 999), "last@example.com"},
		MessageID: strings.Repeat("c", 999),
	}, BodySection: []imapclient.FetchBodySectionBuffer{{
		Section: referencesSection, Bytes: []byte("References: <x@" + id + "x> <y@" + id + "> <z@example.com>\r\n\r\n"),
	}}})

	env := s.Envelope
	if want := strings.Repeat("ã", provider.MaxSubjectChars); env.Subject != want {
		t.Errorf("a subject of %d bytes, want its first %d characters", len(env.Subject), provider.MaxSubjectChars)
	}
	if a := env.From[0]; a.Name != strings.Repeat("ã", provider.MaxNameChars) ||
		a.Mailbox != strings.Repeat("ã", provider.MaxAddressChars) || a.Host != a.Mailbox {
		t.Errorf("a sender of %d, %d and %d bytes", len(a.Name), len(a.Mailbox), len(a.Host))
	}
	if len(env.To) < 1500 || !slices.Equal(env.To[:1500], people(1500)) {
		t.Errorf("the first of the people it went to are not there: %d of them", len(env.To))
	}
	all, bytes := slices.Concat(env.From, env.To, env.Cc, env.Bcc), 0
	for _, a := range all {
		bytes += len(a.Name) + len(a.Mailbox) + len(a.Host)
	}
	if len(env.To) > provider.MaxAddresses || len(env.Cc) > provider.MaxAddresses || bytes > provider.MaxAddressBytes {
		t.Errorf("%d in To, %d in Cc and %d in Bcc, of %d bytes", len(env.To), len(env.Cc), len(env.Bcc), bytes)
	}
	if want := []string{"first@example.com", "last@example.com"}; !slices.Equal(env.InReplyTo, want) || env.MessageID != "" {
		t.Errorf("ids past a line's length were kept: %d in In-Reply-To, a Message-ID of %d bytes",
			len(env.InReplyTo), len(env.MessageID))
	}
	if want := []string{"y@" + id, "z@example.com"}; !slices.Equal(s.References, want) {
		t.Errorf("%d references, want the two that are ids", len(s.References))
	}
}

func TestTheLargestHonestHeadersAreKeptWhole(t *testing.T) {
	// What the provider with the highest limit lets a message go to, with names
	// and addresses as long as people's are, a subject of a few lines, and an id
	// as long as one may be.
	env := &imap.Envelope{
		Date: time.Unix(1_700_000_000, 0), Subject: strings.Repeat("Réunion à 10h ", 100),
		From: people(1), Sender: people(1), ReplyTo: people(2), To: people(provider.MaxAddresses), Cc: people(300),
		InReplyTo: []string{"parent@example.com"}, MessageID: strings.Repeat("m", 986) + "@example.com",
	}
	s := summaryFrom(&imapclient.FetchMessageBuffer{UID: 7, ModSeq: 9, RFC822Size: 11, Envelope: env,
		Flags: []imap.Flag{`\Seen`}, InternalDate: time.Unix(1_700_000_001, 0)})
	if got, want := fmt.Sprintf("%+v", *s.Envelope), fmt.Sprintf("%+v", *env); got != want {
		t.Errorf("the envelope changed:\n%.400s\n%.400s", got, want)
	}
	if s.UID != 7 || s.ModSeq != 9 || s.Size != 11 || !slices.Equal(s.Flags, []imap.Flag{`\seen`}) ||
		!s.InternalDate.Equal(time.Unix(1_700_000_001, 0)) || s.Parts != nil || s.References != nil {
		t.Errorf("the summary = %+v", s)
	}
	if none := summaryFrom(&imapclient.FetchMessageBuffer{UID: 1}); none.Envelope != nil {
		t.Error("a message with no envelope was given one")
	}
}
