package store_test

import (
	"context"
	"fmt"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"

	"github.com/thehappieco/mailie/internal/provider"
	"github.com/thehappieco/mailie/internal/store"
)

// department is n people of a large company, with names and addresses as long as
// people's are.
func department(n int) (sent []imap.Address, read []provider.Address) {
	for i := range n {
		name := fmt.Sprintf("Maria Aparecida <Cida> da Conceição %05d", i)
		email := fmt.Sprintf("maria.aparecida.da.conceicao.%05d@department.example.com", i)
		sent = append(sent, addressed(name, email))
		read = append(read, provider.Address{Name: name, Email: email})
	}
	return sent, read
}

func TestTheLargestHonestMessageIsReadBackWhole(t *testing.T) {
	f := newIndex(t)
	sent := f.gmailFolders()[sentFolder]
	to, readTo := department(provider.MaxAddresses)
	cc, readCc := department(300)
	sum := receivedAt(1, "large", t0)
	sum.Envelope.To, sum.Envelope.Cc = to, cc
	sum.Envelope.Subject = strings.Repeat("Réunion à 10h ", 100)
	sum.Envelope.InReplyTo = []string{"one@example.com", "two@example.com"}
	for i := range provider.MaxIDs {
		sum.References = append(sum.References, fmt.Sprintf("CAF+x=9Zq_4g.k-%024d@mail.gmail.com", i))
	}
	for i := range 900 {
		sum.Parts = append(sum.Parts, provider.PartInfo{Path: []int{i + 2}, MIMEType: "application/pdf", Encoding: "base64",
			Disposition: "attachment", Filename: fmt.Sprintf("relatório %03d.pdf", i), Size: 40, IsAttachment: true})
	}
	f.live(sent, sum)

	id := f.msgID(sent, 1)
	r, err := f.db.Message(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(r.To, readTo) || !slices.Equal(r.Cc, readCc) {
		t.Errorf("read back with %d in To and %d in Cc, want %d and %d", len(r.To), len(r.Cc), len(readTo), len(readCc))
	}
	if r.Subject != sum.Envelope.Subject || r.InReplyTo != "one@example.com two@example.com" ||
		!slices.Equal(r.References, sum.References) || r.MessageID != "large@mail.example.com" || r.GroupKey == "" {
		t.Errorf("read back as %.100q, in reply to %q, %d references, id %q", r.Subject, r.InReplyTo, len(r.References), r.MessageID)
	}
	parts, err := f.db.MessageParts(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if len(parts) != 901 || !parts[0].IsBody || parts[900].Filename != "relatório 899.pdf" || parts[900].PathString() != "901" {
		t.Errorf("read back with %d parts", len(parts))
	}
	rows, err := f.db.SearchMessages(context.Background(), store.MessageQuery{AccountIDs: []string{f.account}, Limit: 10})
	if err != nil || len(rows) != 1 {
		t.Fatalf("listed: %d, %v", len(rows), err)
	}
	if l := rows[0]; l.Subject != sum.Envelope.Subject || !slices.Equal(l.To, readTo[:store.MaxListedAddresses]) ||
		!slices.Equal(l.From, r.From) || l.ID != id || !l.HasAttachments || l.InternalDate != r.InternalDate {
		t.Errorf("listed as %.100q to %d people", l.Subject, len(l.To))
	}
}

// allocated is how many bytes f allocates.
func allocated(f func()) uint64 {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	f()
	runtime.ReadMemStats(&after)
	return after.TotalAlloc - before.TotalAlloc
}

func TestRowsFromBeforeThereWereBoundsAreReadWithinThem(t *testing.T) {
	// A page of messages as an earlier release may have written them, each with
	// far more in several of its texts than one has now.
	const messages = 10
	f := newIndex(t)
	sent := f.gmailFolders()[sentFolder]
	for i := range imap.UID(messages) {
		f.live(sent, receivedAt(i+1, fmt.Sprintf("m%d", i), t0.Add(time.Duration(i)*time.Minute)))
	}
	f.exec(`WITH RECURSIVE n(i) AS (SELECT 0 UNION ALL SELECT i + 1 FROM n WHERE i < 4999),
			people(j) AS (SELECT json_group_array(json_object('name', 'P ' || i, 'email', 'p' || i || '@example.com')) FROM n),
			ids(j) AS (SELECT json_group_array(i || '@example.com') FROM n)
		UPDATE messages SET to_json = (SELECT j FROM people), cc_json = (SELECT j FROM people),
			references_json = (SELECT j FROM ids), in_reply_to = replace(hex(zeroblob(1000)), '0', 'a') || ' last@example.com',
			subject = 'é' || hex(zeroblob(50000)), message_id = hex(zeroblob(500)) || '@example.com'`)
	id := f.msgID(sent, 1)
	f.exec(`DELETE FROM parts WHERE msg_id = ?`, id)
	f.exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < 10000)
		INSERT INTO parts(msg_id, path, mime_type, filename, content_id, is_body, is_attachment)
		SELECT ?, i, 'text/plain', hex(zeroblob(1000)), hex(zeroblob(500)), i = 9000, i > 9990 FROM n`, id)

	ctx := context.Background()
	var (
		rows  []store.MessageRow
		one   store.MessageRow
		parts []provider.PartInfo
		err   error
	)
	read := func(what string, f func()) uint64 {
		t.Helper()
		n := allocated(f)
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		return n
	}
	page := read("a page", func() {
		rows, err = f.db.SearchMessages(ctx, store.MessageQuery{AccountIDs: []string{f.account}, Limit: messages})
	})
	read("one message", func() { one, err = f.db.Message(ctx, id) })
	read("its parts", func() { parts, err = f.db.MessageParts(ctx, id) })
	if most := uint64(messages << 20); page > most {
		t.Errorf("a page took %d bytes, want %d at the most", page, most)
	}

	subject := "é" + strings.Repeat("0", provider.MaxSubjectChars-1)
	if len(rows) != messages || len(rows[0].To) != store.MaxListedAddresses || rows[0].Subject != subject ||
		rows[0].To[99] != (provider.Address{Name: "P 99", Email: "p99@example.com"}) || rows[0].From[0].Email != "sender-m9@example.com" {
		t.Errorf("a page of %d, the first to %d people with a subject of %d bytes", len(rows), len(rows[0].To), len(rows[0].Subject))
	}
	if len(one.To) != provider.MaxAddresses || len(one.Cc) != provider.MaxAddresses || one.Cc[1999].Email != "p1999@example.com" ||
		one.Subject != subject || one.MessageID != "" || one.InReplyTo != "last@example.com" ||
		len(one.References) != provider.MaxIDs || one.References[0] != "0@example.com" || one.References[499] != "4999@example.com" {
		t.Errorf("one message: to %d, cc %d, a subject of %d bytes, id %.20q, in reply to %.40q, %d references", len(one.To),
			len(one.Cc), len(one.Subject), one.MessageID, one.InReplyTo, len(one.References))
	}
	if len(parts) != provider.MaxParts || len(parts[0].Filename) > provider.MaxIDBytes || parts[0].ContentID != "" ||
		!slices.ContainsFunc(parts, func(p provider.PartInfo) bool { return p.IsBody && p.PathString() == "9000" }) ||
		!parts[len(parts)-1].IsAttachment || parts[len(parts)-10].PathString() != "9991" {
		t.Errorf("%d parts, the last %s", len(parts), parts[len(parts)-1].PathString())
	}
}

func TestWhomAMailboxWritesToIsReadUpToABound(t *testing.T) {
	// Messages an earlier release may have written, each to thousands of people
	// with no name: none of them ends the reading by having told it all.
	f := newIndex(t)
	sent := f.gmailFolders()[sentFolder]
	sums := []provider.Summary{}
	for i := range imap.UID(120) {
		sums = append(sums, sentTo(i+1, time.Duration(i)*time.Minute, nil))
	}
	f.live(sent, sums...)
	f.exec(`WITH RECURSIVE n(i) AS (SELECT 0 UNION ALL SELECT i + 1 FROM n WHERE i < 9999)
		UPDATE messages SET to_json = (SELECT json_group_array(json_object('email', 'p' || i || '@' || hex(zeroblob(20)) || '.example')) FROM n)`)
	var people []provider.Address
	n := allocated(func() { people = f.correspondents() })
	if len(people) != store.MaxCorrespondents || !strings.HasPrefix(people[499].Email, "p499@") {
		t.Errorf("it writes to %d people", len(people))
	}
	if n > 250<<20 {
		t.Errorf("reading them took %d bytes", n)
	}
}

func TestAStoredListThatIsNoListIsReadAsNoneAndOneCutShortAsWhatIsWholeOfIt(t *testing.T) {
	f := newIndex(t)
	inbox := f.gmailFolders()["INBOX"]
	f.live(inbox, mail(1, "a"))
	id := f.msgID(inbox, 1)
	for raw, want := range map[string]int{
		``: 0, `null`: 0, `{}`: 0, `"x"`: 0, `[1]`: 0, `[]`: 0,
		`[{"email":"a@x"},{"email":"b@x"`: 1, `[{"email":"a@x"}`: 1, `[{"email":"a@x"},{"email":"b@x"}]`: 2,
	} {
		f.exec(`UPDATE messages SET to_json = ?`, raw)
		r, err := f.db.Message(context.Background(), id)
		if err != nil || r.To == nil || len(r.To) != want {
			t.Errorf("%s is read as %+v, %v", raw, r.To, err)
		}
	}
}
