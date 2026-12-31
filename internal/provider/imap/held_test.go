package imap

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"net/http/httptest"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"

	"github.com/thehappieco/mailie/internal/provider"
)

// heapNow is what is in use, once nothing that is not is left.
func heapNow() int64 {
	runtime.GC()
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return int64(m.HeapAlloc) //nolint:gosec // a figure of a test's
}

// TestAnAnswerIsCountedAtNoLessThanItTakes holds the figure for a word
// (eachWord) to what go-imap makes of the answers that take the most.
func TestAnAnswerIsCountedAtNoLessThanItTakes(t *testing.T) {
	pairs := func(n int) string {
		var b strings.Builder
		for i := range n {
			fmt.Fprintf(&b, "\"%x\" \"\" ", i)
		}
		return strings.TrimSpace(b.String())
	}
	small := `("" "" ("a" "a") NIL NIL "" 1 NIL ("" ("a" "a")))`
	person := `("" NIL "a" "b")`
	shapes := map[string]string{
		"many small parts":   "BODYSTRUCTURE (" + strings.Repeat(small, 8000) + ` "")`,
		"one part of names":  `BODYSTRUCTURE ("text" "a" (` + pairs(40_000) + `) NIL NIL "" 1 1)`,
		"parts of few names": "BODYSTRUCTURE (" + strings.Repeat(`("" "" (`+pairs(9)+`) NIL NIL "" 1)`, 4000) + ` "")`,
		"many languages":     `BODYSTRUCTURE ("" "" NIL NIL NIL "" 1 NIL NIL (` + strings.TrimSpace(strings.Repeat(`"" `, 100_000)) + `))`,
		"people":             `ENVELOPE ("" "" ` + strings.Repeat("("+strings.Repeat(person, 2000)+") ", 6) + `"" "")`,
		"flags":              "FLAGS (" + strings.TrimSpace(strings.Repeat("a ", 4000)) + ")",
	}
	for name, shape := range shapes {
		const messages = 4
		var say strings.Builder
		for i := range messages {
			fmt.Fprintf(&say, "* %d FETCH (UID %d %s)\r\n", i+1, i+1, shape)
		}
		s := hostile{caps: "UIDPLUS MOVE", exists: 100, say: func(c net.Conn, tag, got string) bool {
			if !strings.HasPrefix(got, "UID FETCH") {
				return false
			}
			_, _ = c.Write([]byte(say.String() + tag + " OK done\r\n"))
			return true
		}}.open(t, provider.RoleSync)
		var kept []*imapclient.FetchMessageBuffer
		before := heapNow()
		err := s.run(context.Background(), fetchTimeout, func() error {
			cmd := s.client.Fetch(uidsUpTo(100), &imap.FetchOptions{UID: true, Flags: true, Envelope: true, BodyStructure: &imap.FetchItemBodyStructure{Extended: true}})
			for msg := cmd.Next(); msg != nil; msg = cmd.Next() {
				kept = append(kept, collect(msg))
			}
			return cmd.Close()
		})
		took := heapNow() - before
		if err != nil || len(kept) != messages {
			t.Fatalf("%s: %d messages, %v", name, len(kept), err)
		}
		counted := messages * weighs([]byte("* 1 FETCH (UID 1 "+shape+")\r\n"))
		t.Logf("%-20s takes %6d KB, counted %6d KB: %.2f of it", name, took>>10, counted>>10, float64(took)/float64(counted))
		if took > counted+64<<10 {
			t.Errorf("%s take %d bytes, and are counted as %d", name, took, counted)
		}
		runtime.KeepAlive(kept)
	}
}

// together has the connections of this test hold that much and no more.
func together(t *testing.T, most int64) *held {
	t.Helper()
	was := byAll
	byAll = &held{most: most, by: map[*wire]*share{}}
	t.Cleanup(func() { byAll = was })
	return byAll
}

// now is what is counted for all of them, and for how many.
func (h *held) now() (all int64, connections int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.all, len(h.by)
}

// everyOther is a server whose folder has that many messages found in it, each a
// range of its own.
func everyOther(n int) hostile {
	var found strings.Builder
	found.WriteString("* SEARCH")
	for i := range n {
		fmt.Fprintf(&found, " %d", 2*i+1)
	}
	return says(uint32(2*n), "UID SEARCH", found.String()+"\r\n") //nolint:gosec // a figure of a test's
}

func TestPastWhatAllHoldTheConnectionThatHoldsTheMostIsEndedAndNoOther(t *testing.T) {
	// Three servers, of which none says more than one may, and together they do.
	// Whoever is asking when it is too much, the one that holds the most ends,
	// and a mailbox that holds little loses nothing, in the middle of a FETCH.
	h := together(t, 3<<20)
	finds := func(n int) (*session, []imap.UID, error) {
		sess := everyOther(n).open(t, provider.RoleSync)
		uids, err := sess.UIDs(t.Context(), uidsUpTo(0), time.Time{})
		return sess, uids, err
	}
	most, uids, err := finds(120_000)
	if err != nil || len(uids) != 120_000 {
		t.Fatalf("%d messages were found, and %v", len(uids), err)
	}
	var said strings.Builder
	for uid := range 50 {
		said.WriteString(described(uid+1, plainEnvelope, plainStructure, references))
	}
	honest := says(100, "UID FETCH", said.String()).open(t, provider.RoleSync)
	n := 0
	err = honest.FetchSummaries(t.Context(), uidsUpTo(100), 0, func(provider.Summary) error {
		if n++; n > 1 {
			return nil
		}
		if _, uids, err := finds(100_000); err != nil || len(uids) != 100_000 {
			t.Errorf("the one that asked last found %d messages, and %v", len(uids), err)
		}
		return nil
	})
	if err != nil || n != 50 {
		t.Errorf("the one that holds little read %d messages, and %v", n, err)
	}
	if err := honest.Noop(t.Context()); err != nil {
		t.Errorf("its next command: %v", err)
	}
	refusedAnswer(t, most, most.Noop(t.Context()))
	if all, connections := h.now(); all > h.most || connections != 2 {
		t.Errorf("%d connections are counted for %d KB", connections, all>>10)
	}
}

func TestOneConnectionThatHoldsMoreThanAllMayIsEndedInTheMiddleOfWhatItSays(t *testing.T) {
	together(t, 1<<20)
	sess := everyOther(200_000).open(t, provider.RoleSync)
	uids, err := sess.UIDs(t.Context(), uidsUpTo(0), time.Time{})
	if err == nil {
		t.Fatalf("%d messages were found", len(uids))
	}
	refusedAnswer(t, sess, err)
}

func TestWhatAConnectionBroughtCountsForNothingOnceItIsDone(t *testing.T) {
	// Counted while somebody takes it, no more kept than a batch of it, and
	// nothing after: a connection that lasts for days holds what it holds now.
	h := together(t, 64<<20)
	parts := "(" + strings.Repeat(plainStructure, 400) + ` "MIXED")`
	var said strings.Builder
	for uid := range 100 {
		said.WriteString(described(uid+1, plainEnvelope, parts, references))
	}
	sess := says(100, "UID FETCH", said.String()).open(t, provider.RoleSync)
	var highest int64
	if err := sess.FetchSummaries(t.Context(), uidsUpTo(100), 0, func(provider.Summary) error {
		all, _ := h.now()
		highest = max(highest, all)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if one := weighs([]byte(parts)); highest < one || highest > maxKept+8*one {
		t.Errorf("%d KB were counted at the most, for messages of %d KB", highest>>10, one>>10)
	}
	if err := sess.Noop(t.Context()); err != nil {
		t.Fatal(err)
	}
	if all, connections := h.now(); all != 0 || connections != 1 {
		t.Errorf("%d bytes are counted for %d connections once it was done", all, connections)
	}
	if _, err := sess.ListFolders(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	_ = sess.Close()
	closedWithin(t, sess)
	if all, connections := h.now(); all != 0 || connections != 0 {
		t.Errorf("%d bytes are counted for %d connections once it ended", all, connections)
	}
}

func TestAListingIsHeldToWhatTheMostFoldersTake(t *testing.T) {
	// As many folders as there may be, under names as long as servers allow,
	// each with its figures, are listed. One that says much more of each is not.
	var honest, heavy strings.Builder
	for i := range maxFolders {
		name := fmt.Sprintf("Folder %d %s", i, strings.Repeat("n", 500))
		fmt.Fprintf(&honest, "* LIST (\\HasNoChildren \\Marked) \"/\" \"%s\"\r\n"+
			"* STATUS \"%s\" (MESSAGES 1 UIDNEXT 9 UIDVALIDITY 7 UNSEEN 1 HIGHESTMODSEQ 99)\r\n", name, name)
	}
	sess := hostileWith("LIST-STATUS CONDSTORE", says(0, "LIST", honest.String())).open(t, provider.RoleSync)
	if folders, err := sess.ListFolders(t.Context(), true); err != nil || len(folders) != maxFolders {
		t.Errorf("%d folders were listed, and %v", len(folders), err)
	}
	attributes := strings.TrimSpace(strings.Repeat("\\A ", 200))
	for i := range maxFolders {
		fmt.Fprintf(&heavy, "* LIST (%s) \"/\" \"Folder %d\"\r\n", attributes, i)
	}
	sess = says(0, "LIST", heavy.String()).open(t, provider.RoleSync)
	folders, err := sess.ListFolders(t.Context(), false)
	if err == nil {
		t.Fatalf("%d folders were listed", len(folders))
	}
	refusedAnswer(t, sess, err)
}

func TestAMessageSaidAgainWhileItIsReadIsReadOnceAndCostsNothingBesideIt(t *testing.T) {
	// A server says a message again when it changes while it answers: all of it,
	// or what changed alone. Whoever asked has it once, as go-imap hands it on,
	// and everything beside it: what changed is asked for by the next pass, from
	// where the folder stood when it was opened.
	h := together(t, 64<<20)
	whole := described(1, plainEnvelope, plainStructure, references)
	again := strings.Replace(whole, `FLAGS (\Seen)`, `FLAGS (\Seen \Flagged)`, 1)
	sess := says(100, "UID FETCH", whole+described(2, plainEnvelope, plainStructure, references)+again+
		"* 2 FETCH (UID 2 FLAGS (\\Answered))\r\n"+described(3, plainEnvelope, plainStructure, references)).open(t, provider.RoleSync)
	var said []string
	if err := sess.FetchSummaries(t.Context(), uidsUpTo(100), 0, func(sum provider.Summary) error {
		said = append(said, fmt.Sprintf("%d %s %s %d", sum.UID, sum.Flags, sum.Envelope.Subject, len(sum.Parts)))
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if want := []string{`1 [\seen] Fatura 1`, `2 [\seen] Fatura 1`, `3 [\seen] Fatura 1`}; !slices.Equal(said, want) {
		t.Errorf("they were read as %q", said)
	}
	if err := sess.Noop(t.Context()); err != nil {
		t.Errorf("the connection was not left as it was: %v", err)
	}
	if all, _ := h.now(); all != 0 {
		t.Errorf("%d bytes are counted once it was done", all)
	}
}

func TestWhatAFolderIsSaidToBeIsKeptOnlyAsFarAsThereAreWordsForIt(t *testing.T) {
	said := `\HasNoChildren \Marked \Subscribed \NonExistent \Remote \Important \Sent`
	sess := says(0, "LIST", "* LIST ("+said+strings.Repeat(` \Another`, 1000)+") \"/\" \"Enviados\"\r\n").open(t, provider.RoleSync)
	folders, err := sess.ListFolders(t.Context(), false)
	if err != nil || len(folders) != 1 {
		t.Fatalf("%d folders, and %v", len(folders), err)
	}
	kept := 0
	for _, attr := range folders[0].Attrs {
		kept += len(attr) + 1
	}
	if !folders[0].HasAttr(imap.MailboxAttrSent) || kept > maxAttributes {
		t.Errorf("%d bytes were kept of %q", kept, folders[0].Attrs[:7])
	}
}

func TestWhoeverHoldsLittleInManyMailboxesPaysForThemAndNobodyElseDoes(t *testing.T) {
	// One mailbox with a large folder, and many of somebody else's that hold less
	// each and more together.
	together(t, 3<<20)
	finds := func(whose string, n int) *session {
		server := everyOther(n)
		server.whose = whose
		sess := server.open(t, provider.RoleSync)
		if uids, err := sess.UIDs(t.Context(), uidsUpTo(0), time.Time{}); err != nil || len(uids) != n {
			t.Fatalf("%d messages were found, and %v", len(uids), err)
		}
		return sess
	}
	honest := finds("wsp_ana", 60_000)
	var many []*session
	for range 12 {
		many = append(many, finds("wsp_other", 20_000))
	}
	if err := honest.Noop(t.Context()); err != nil {
		t.Errorf("the large mailbox of somebody else was ended: %v", err)
	}
	ended := 0
	for _, sess := range many {
		if sess.Noop(t.Context()) != nil {
			ended++
		}
	}
	if ended == 0 || ended == len(many) {
		t.Errorf("%d of %d mailboxes that hold too much together were ended", ended, len(many))
	}
}

func TestTheFiguresOfAFolderCountForLittleMoreThanTheyTake(t *testing.T) {
	// A mailbox of ten thousand folders keeps its listing for as long as it
	// syncs, and there may be many such mailboxes.
	h := together(t, 64<<20)
	var folders strings.Builder
	for i := range 10_000 {
		fmt.Fprintf(&folders, "* LIST (\\HasNoChildren) \"/\" \"Projects/Folder %05d\"\r\n"+
			"* STATUS \"Projects/Folder %05d\" (MESSAGES 0 UIDNEXT 1 UIDVALIDITY 7 UNSEEN 0 HIGHESTMODSEQ 1)\r\n", i, i)
	}
	sess := hostileWith("LIST-STATUS CONDSTORE", says(0, "LIST", folders.String())).open(t, provider.RoleSync)
	before := heapNow()
	listed, err := sess.ListFolders(t.Context(), true)
	if err != nil || len(listed) != 10_000 {
		t.Fatalf("%d folders were listed, and %v", len(listed), err)
	}
	took := heapNow() - before
	if all, _ := h.now(); all < took || all > 8<<20 {
		t.Errorf("ten thousand folders take %d KB and are counted as %d KB", took>>10, all>>10)
	}
	runtime.KeepAlive(listed)
}

func TestOneLongCommandIsNotKeptForTheOnesAfterIt(t *testing.T) {
	sess := says(100, "UID SEARCH", "* SEARCH 1\r\n").open(t, provider.RoleSync)
	var many imap.UIDSet
	for uid := range imap.UID(100_000) {
		many.AddNum(2*uid + 1)
	}
	if _, err := sess.UIDs(t.Context(), many, time.Time{}); err != nil {
		t.Fatal(err)
	}
	if n := cap(sess.wire.line); n > maxLine {
		t.Errorf("%d bytes of a command are kept", n)
	}
}

func TestEndingAConnectionThatTakesNothingKeepsNobodyWaiting(t *testing.T) {
	// Over TLS, whose close waits for the other side to take its last words.
	server := httptest.NewTLSServer(nil)
	defer server.Close()
	near, far := net.Pipe()
	t.Cleanup(func() { _ = far.Close() })
	go func() { _ = tls.Server(far, server.TLS).Handshake() }()     // and reads no more
	conn := tls.Client(near, &tls.Config{InsecureSkipVerify: true}) //nolint:gosec // the test's own server
	if err := conn.HandshakeContext(t.Context()); err != nil {
		t.Fatal(err)
	}
	w := newWire(conn, "", func(error) {})
	began := time.Now()
	w.outweighed()
	if took := time.Since(began); took > 2*time.Second {
		t.Errorf("it took %s", took)
	}
}
