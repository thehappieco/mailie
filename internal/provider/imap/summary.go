package imap

import (
	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"

	"github.com/thehappieco/mailie/internal/provider"
)

// What a FETCH of summaries answered, as the rest of the server knows it. Every
// figure of provider's (MaxParts and the ones beside it) is applied here, before
// a message is counted, compared, held or written: nothing after this meets one
// that is any larger.

// summaryFrom flattens what a FETCH returned.
func summaryFrom(buf *imapclient.FetchMessageBuffer) provider.Summary {
	out := provider.Summary{
		UID:          buf.UID,
		ModSeq:       buf.ModSeq,
		Flags:        normalizeFlags(buf.Flags),
		Envelope:     keepEnvelope(buf.Envelope),
		InternalDate: buf.InternalDate,
		Size:         buf.RFC822Size,
		References:   parseReferences(buf.FindBodySection(referencesSection)),
	}
	if buf.BodyStructure != nil {
		out.Parts = FlattenBodyStructure(buf.BodyStructure)
	}
	return out
}

// keepEnvelope is a copy of env within the bounds. It holds nothing of env's
// lists, so what is left out of them is let go of at once.
func keepEnvelope(env *imap.Envelope) *imap.Envelope {
	if env == nil {
		return nil
	}
	room := provider.MaxAddressBytes
	out := &imap.Envelope{
		Date: env.Date, Subject: provider.Cut(env.Subject, provider.MaxSubjectChars),
		From: keepAddresses(env.From, &room), Sender: keepAddresses(env.Sender, &room),
		ReplyTo: keepAddresses(env.ReplyTo, &room), To: keepAddresses(env.To, &room),
		Cc: keepAddresses(env.Cc, &room), Bcc: keepAddresses(env.Bcc, &room),
		InReplyTo: provider.KeepIDs(env.InReplyTo),
	}
	if len(env.MessageID) <= provider.MaxIDBytes {
		out.MessageID = env.MessageID
	}
	return out
}

// keepAddresses is the first addresses of a header, as many as MaxAddresses and
// the room the message has left for the text of them.
func keepAddresses(in []imap.Address, room *int) []imap.Address {
	in = in[:min(len(in), provider.MaxAddresses)]
	out := make([]imap.Address, 0, len(in))
	for _, a := range in {
		a = imap.Address{
			Name:    provider.Cut(a.Name, provider.MaxNameChars),
			Mailbox: provider.Cut(a.Mailbox, provider.MaxAddressChars),
			Host:    provider.Cut(a.Host, provider.MaxAddressChars),
		}
		if *room -= len(a.Name) + len(a.Mailbox) + len(a.Host); *room < 0 {
			break
		}
		out = append(out, a)
	}
	return out
}
