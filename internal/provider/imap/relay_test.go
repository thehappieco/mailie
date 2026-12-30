package imap_test

import (
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	goimap "github.com/emersion/go-imap/v2"

	"github.com/thehappieco/mailie/internal/provider"
	"github.com/thehappieco/mailie/internal/provider/providertest"
)

// summariesThrough opens the mailbox behind the relay at addr and asks for the
// summaries of the first two messages of its inbox.
func summariesThrough(t *testing.T, addr string) (got []goimap.UID, err error) {
	t.Helper()
	mb := scriptedMailboxWith(t, provider.Config{
		Kind: provider.KindIMAP, IMAPAddr: addr,
		Credentials: provider.Credentials{User: "ana@mail.example", Password: awkward},
	})
	sess, err := mb.Open(t.Context(), provider.RoleSync)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = sess.Close() }()
	if _, err := sess.Select(t.Context(), "INBOX", true, 0); err != nil {
		t.Fatal(err)
	}
	err = sess.FetchSummaries(t.Context(), goimap.UIDSetNum(1, 2), 0, func(s provider.Summary) error {
		got = append(got, s.UID)
		return nil
	})
	return got, err
}

func TestARealServersAnswerCutOrBrokenOnItsWayIsToldApart(t *testing.T) {
	srv := providertest.NewIMAPServer(t, providertest.IMAPOptions{User: "ana@mail.example", Password: awkward})
	srv.Append(t, "INBOX", sampleMessage, nil, time.Time{})
	srv.Append(t, "INBOX", strings.Replace(sampleMessage, "Subject:", "References: <a@example.com>\r\nSubject:", 1), nil, time.Time{})

	var (
		length atomic.Int64
		change atomic.Pointer[func([]byte) ([]byte, providertest.End)]
	)
	relay := providertest.NewRelay(t, srv.Addr, "UID FETCH", func(_ string, answer []byte) ([]byte, providertest.End) {
		length.Store(int64(len(answer)))
		if fn := change.Load(); fn != nil {
			return (*fn)(answer)
		}
		return answer, providertest.GoesOn
	})
	if got, err := summariesThrough(t, relay.Addr); err != nil || len(got) != 2 {
		t.Fatalf("the whole answer gave %v and %v", got, err)
	}
	whole := int(length.Load())

	for _, end := range []providertest.End{providertest.HangsUp, providertest.Resets} {
		// Up to the line that ends the command, which may do without its end.
		for at := 0; at < whole-32; at += 11 {
			cut := func(answer []byte) ([]byte, providertest.End) { return answer[:at], end }
			change.Store(&cut)
			_, err := summariesThrough(t, relay.Addr)
			if !errors.Is(err, provider.ErrConnClosed) || errors.Is(err, provider.ErrUnreadable) {
				t.Fatalf("cut after %d of %d bytes (end %d): %v (class %s), want a connection that closed",
					at, whole, end, err, provider.Class(err))
			}
		}
	}

	// The same answers, whole, with one bracket of a message's description
	// missing.
	for _, item := range []string{"ENVELOPE (", "BODYSTRUCTURE ("} {
		broken := func(answer []byte) ([]byte, providertest.End) {
			if !strings.Contains(string(answer), item) {
				t.Errorf("the answer holds no %q: %q", item, answer)
			}
			return []byte(strings.Replace(string(answer), item, strings.TrimSuffix(item, "("), 1)), providertest.GoesOn
		}
		change.Store(&broken)
		_, err := summariesThrough(t, relay.Addr)
		if !errors.Is(err, provider.ErrUnreadable) {
			t.Errorf("a broken %s: %v (class %s), want an answer that cannot be read", item, err, provider.Class(err))
		}
	}
}
