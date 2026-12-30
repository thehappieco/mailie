package imap

import (
	"bufio"
	"bytes"
	"strings"

	"github.com/emersion/go-message"
	gomail "github.com/emersion/go-message/mail"
	"github.com/emersion/go-message/textproto"

	"github.com/thehappieco/mailie/internal/provider"
)

// parseReferences reads the ids out of a References header block, without
// their angle brackets. A header the strict parser refuses — they exist in
// the wild — falls back to whitespace-separated tokens, because a thread with
// one odd id is still a thread.
func parseReferences(raw []byte) []string {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	h, err := textproto.ReadHeader(bufio.NewReader(bytes.NewReader(raw)))
	if err != nil {
		return nil
	}
	header := gomail.Header{Header: message.Header{Header: h}}
	if ids, err := header.MsgIDList("References"); err == nil {
		return provider.KeepIDs(ids)
	}
	var ids []string
	for _, tok := range strings.Fields(header.Get("References")) {
		ids = append(ids, strings.Trim(tok, "<>"))
	}
	return provider.KeepIDs(ids)
}
