package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/emersion/go-imap/v2"

	"github.com/thehappieco/mailie/internal/provider"
)

// Reading the index: search, one message and the people a mailbox writes to,
// for the API. Nothing here writes. Reading a message fetches its body from
// the mail server, which is the service's business; what the index holds is
// metadata only, and that is all these return.

// ErrNoMessage is a message id that is not in the index.
var ErrNoMessage = errors.New("store: no such message")

// ErrBadMatch is search text the full-text index cannot take: too long, or
// too many words.
var ErrBadMatch = errors.New("store: unusable search text")

// Search text limits. A person types a few words; a query past these is not
// a search, and a long MATCH expression is work for nothing.
const (
	MaxMatchRunes = 256
	MaxMatchTerms = 16
)

// Bounds of Correspondents.
const (
	// MaxCorrespondents is the most people it names.
	MaxCorrespondents = 500
	// MaxSentRead is the most messages of the Sent folder it reads, the
	// newest ones.
	MaxSentRead = 2000
	// maxSentBytes is the most it reads of their recipients in all: what
	// MaxSentRead messages to a hundred people each come to.
	maxSentBytes = 16 << 20
)

// MaxListedAddresses is the most addresses of From, and of To, a listing gives
// of each message: as many as a message sent from here may go to.
const MaxListedAddresses = 100

// MessageRow is one indexed message as the API presents it.
type MessageRow struct {
	ID                int64
	AccountID         string
	FolderID          int64
	FolderName        string // what SELECT takes
	FolderDisplayName string
	FolderRole        provider.FolderRole
	UIDValidity       uint32
	UID               imap.UID
	MessageID         string // the RFC 5322 header, bare
	GroupKey          string // the message's identity within the account (GroupKey)
	InReplyTo         string // bare ids, space-separated
	References        []string
	Subject           string
	From, To, Cc      []provider.Address
	Bcc, ReplyTo      []provider.Address
	Date              int64 // the Date header; 0 when unparsable
	InternalDate      int64
	Size              int64
	Seen, Flagged     bool
	Answered, Draft   bool
	HasAttachments    bool
	// Vanished is a row missing from its folder at the last diff; Stale one
	// waiting for a UIDVALIDITY resync to find its new UID. Neither can be
	// read from the server as indexed.
	Vanished bool
	Stale    bool
}

// Cursor is a position in the listing order: (internal_date DESC, id DESC).
type Cursor struct {
	InternalDate int64
	ID           int64
}

// MessageQuery is a search of the index.
type MessageQuery struct {
	// AccountIDs are the accounts searched. Required: an empty list finds
	// nothing, never everything.
	AccountIDs []string
	// FolderID limits the search to one folder, whose rows are all listed.
	// Without it every message is listed once: label copies (Gmail shows a
	// message once per label) are folded into the group's primary row.
	FolderID int64
	// Match is a full-text expression from MatchQuery; empty matches all.
	Match string
	// From is a substring of the sender's name or address.
	From string
	// Seen, Flagged and HasAttachments filter when set.
	Seen, Flagged, HasAttachments *bool
	// Since and Until bound the INTERNALDATE, in unix seconds: Since
	// inclusive, Until exclusive. Zero is unbounded.
	Since, Until int64
	// After continues a listing: only rows after this position.
	After *Cursor
	// Limit caps the rows returned.
	Limit int
}

// What is read of a row, one message alone and a page of them. A row written
// before what is kept of a message had a bound (provider's MaxParts and the
// figures beside it) may hold megabytes of any of its texts, so each is cut as
// it is read, before it is copied out of SQLite: a list to twice the text all of
// a message's addresses, or its ids, come to, which leaves room for the JSON
// around them, and on a page to some three hundred characters for each address
// given. A page has none of what no listing shows.
var (
	messageRowColumns = rowColumnsAs(
		fmt.Sprintf(`CASE WHEN octet_length(m.message_id) > %d THEN '' ELSE m.message_id END`, provider.MaxIDBytes),
		`m.group_key`, storedList("in_reply_to"), storedList("references_json"), storedList("from_json"),
		storedList("to_json"), storedList("cc_json"), storedList("bcc_json"), storedList("reply_to_json"))
	listedRowColumns = rowColumnsAs(`''`, `''`, `''`, `'[]'`,
		fmt.Sprintf(`substr(m.from_json, 1, %d)`, pageListChars), fmt.Sprintf(`substr(m.to_json, 1, %d)`, pageListChars),
		`'[]'`, `'[]'`, `'[]'`)
)

const (
	storedListChars = 2 * provider.MaxAddressBytes
	pageListChars   = 32 << 10
)

func storedList(column string) string {
	return fmt.Sprintf(`substr(m.%s, 1, %d)`, column, storedListChars)
}

func rowColumnsAs(messageID, groupKey, inReplyTo, references, from, to, cc, bcc, replyTo string) string {
	return fmt.Sprintf(`m.id, m.account_id, m.folder_id, f.name, f.display_name, f.role, m.uidvalidity, m.uid,
	%s, %s, %s, %s, substr(m.subject, 1, %d), %s, %s, %s, %s, %s, m.date, m.internal_date, m.size, m.seen, m.flagged,
	m.answered, m.draft, m.has_attachments, m.vanished_at, m.stale`,
		messageID, groupKey, inReplyTo, references, provider.MaxSubjectChars, from, to, cc, bcc, replyTo)
}

// scanMessageRow reads one row, and at most addresses of each of its headers.
func scanMessageRow(sc interface{ Scan(...any) error }, addresses int) (MessageRow, error) {
	var (
		r                                             MessageRow
		role, refs, from, to, cc, bcc, replyTo        string
		seen, flagged, answered, draft, attach, stale int
		vanished                                      int64
	)
	err := sc.Scan(&r.ID, &r.AccountID, &r.FolderID, &r.FolderName, &r.FolderDisplayName, &role, &r.UIDValidity,
		&r.UID, &r.MessageID, &r.GroupKey, &r.InReplyTo, &refs, &r.Subject, &from, &to, &cc, &bcc, &replyTo, &r.Date,
		&r.InternalDate, &r.Size, &seen, &flagged, &answered, &draft, &attach, &vanished, &stale)
	if err != nil {
		return MessageRow{}, err
	}
	r.FolderRole = provider.FolderRole(role)
	r.InReplyTo = strings.Join(provider.KeepIDs(strings.Fields(r.InReplyTo)), " ")
	r.References = provider.KeepIDs(firstOf[string](refs, storedListChars))
	room := provider.MaxAddressBytes
	r.From, r.ReplyTo = addressList(from, addresses, &room), addressList(replyTo, addresses, &room)
	r.To, r.Cc = addressList(to, addresses, &room), addressList(cc, addresses, &room)
	r.Bcc = addressList(bcc, addresses, &room)
	r.Seen, r.Flagged, r.Answered, r.Draft = seen != 0, flagged != 0, answered != 0, draft != 0
	r.HasAttachments, r.Vanished, r.Stale = attach != 0, vanished != 0, stale != 0
	return r, nil
}

// addressList reads the first addresses of a stored list, most of them at most
// and as many as the message has room left for the text of, each no longer than
// one is kept.
func addressList(raw string, most int, room *int) []provider.Address {
	out := firstOf[provider.Address](raw, most)
	for i, a := range out {
		a = provider.Address{
			Name:  provider.Cut(a.Name, provider.MaxNameChars),
			Email: provider.Cut(a.Email, 2*provider.MaxAddressChars+1),
		}
		// The @ is not counted, as it is not where a message is kept.
		if *room -= len(a.Name) + max(len(a.Email)-1, 0); *room < 0 {
			return out[:i]
		}
		out[i] = a
	}
	return out
}

// firstOf reads the first values of a stored list, most of them at most. One
// cut short is as many of them as are whole, and a value that is no list is
// shown as none rather than failing the listing it is in.
func firstOf[T any](raw string, most int) []T {
	out := []T{}
	if raw == "[]" {
		return out
	}
	dec := json.NewDecoder(strings.NewReader(raw))
	if open, err := dec.Token(); err != nil || open != json.Delim('[') {
		return out
	}
	for len(out) < most && dec.More() {
		var v T
		if err := dec.Decode(&v); err != nil {
			break
		}
		out = append(out, v)
	}
	return out
}

// matching is held by the one search that is reading the full-text index, in
// the whole process. What a word begins is gathered from every mailbox's
// messages before the first row is answered, in memory SQLite takes outside
// the Go heap, where GOMEMLIMIT does not see it: how much is what senders
// wrote, and it is not to be multiplied by how many people search at once. An
// ordinary search takes milliseconds, so its turn comes at once.
var matching = make(chan struct{}, 1)

// takeMatching waits for the full-text index for as long as ctx lives, and
// returns what gives it back.
func takeMatching(ctx context.Context) (giveBack func(), err error) {
	select {
	case matching <- struct{}{}:
		return func() { <-matching }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// SearchMessages lists the rows matching q, newest first by INTERNALDATE and
// then by id, which is the order a Cursor continues. Rows that are gone from
// their folder (vanished) or waiting for a resync (stale) are never listed.
//
// One with text (q.Match) waits its turn at the full-text index, holding no
// connection meanwhile, so that what waits keeps no other read waiting.
//
// Each row has what a listing shows of a message: its subject, the first
// MaxListedAddresses of From and of To, its dates and its flags. Its ids and
// its other headers are left empty; Message reads them.
func (s *Store) SearchMessages(ctx context.Context, q MessageQuery) ([]MessageRow, error) {
	if len(q.AccountIDs) == 0 || q.Limit <= 0 {
		return []MessageRow{}, nil
	}
	var (
		where []string
		args  []any
	)
	add := func(clause string, v ...any) {
		where = append(where, clause)
		args = append(args, v...)
	}
	add(`m.account_id IN (`+placeholders(len(q.AccountIDs))+`)`, anys(q.AccountIDs)...)
	// Spelled out as the partial indexes are, so the planner can use them.
	add(`m.vanished_at = 0`)
	add(`m.stale = 0`)
	if q.FolderID != 0 {
		add(`m.folder_id = ?`, q.FolderID)
	} else {
		add(`m.dup_of IS NULL`)
	}
	if q.Match != "" {
		add(`m.id IN (SELECT rowid FROM messages_fts WHERE messages_fts MATCH ?)`, q.Match)
	}
	if from := strings.TrimSpace(q.From); from != "" {
		add(`m.from_text LIKE ? ESCAPE '\'`, "%"+escapeLike(from)+"%")
	}
	if q.Seen != nil {
		add(`m.seen = ?`, boolInt(*q.Seen))
	}
	if q.Flagged != nil {
		add(`m.flagged = ?`, boolInt(*q.Flagged))
	}
	if q.HasAttachments != nil {
		add(`m.has_attachments = ?`, boolInt(*q.HasAttachments))
	}
	if q.Since != 0 {
		add(`m.internal_date >= ?`, q.Since)
	}
	if q.Until != 0 {
		add(`m.internal_date < ?`, q.Until)
	}
	if q.After != nil {
		add(`(m.internal_date < ? OR (m.internal_date = ? AND m.id < ?))`,
			q.After.InternalDate, q.After.InternalDate, q.After.ID)
	}
	args = append(args, q.Limit)

	//nolint:gosec // G202: every clause above is a constant; values are bound
	query := `SELECT ` + listedRowColumns + ` FROM messages m JOIN folders f ON f.id = m.folder_id
		WHERE ` + strings.Join(where, " AND ") + `
		ORDER BY m.internal_date DESC, m.id DESC LIMIT ?`
	if q.Match != "" {
		giveBack, err := takeMatching(ctx)
		if err != nil {
			return nil, fmt.Errorf("store: search messages: %w", err)
		}
		defer giveBack() // after the rows are closed, whatever ends this
	}
	rows, err := s.r.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("store: search messages: %w", err)
	}
	//nolint:errcheck // read to the end below
	defer func() { _ = rows.Close() }()
	out := []MessageRow{}
	for rows.Next() {
		r, err := scanMessageRow(rows, MaxListedAddresses)
		if err != nil {
			return nil, fmt.Errorf("store: search messages: %w", err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: search messages: %w", err)
	}
	return out, nil
}

// Message reads one row, whatever its state: the caller decides what a
// vanished or stale row means.
func (s *Store) Message(ctx context.Context, id int64) (MessageRow, error) {
	r, err := scanMessageRow(s.r.QueryRowContext(ctx, `SELECT `+messageRowColumns+`
		FROM messages m JOIN folders f ON f.id = m.folder_id WHERE m.id = ?`, id), provider.MaxAddresses)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return MessageRow{}, ErrNoMessage
	case err != nil:
		return MessageRow{}, fmt.Errorf("store: read message: %w", err)
	}
	return r, nil
}

// partsQuery reads a message's parts, no more of them and none longer than one
// indexed now has (provider.MaxParts and the figures beside it), whenever its
// rows were written: the bodies and the attachments before the others.
var partsQuery = fmt.Sprintf(`SELECT path, substr(mime_type, 1, %[2]d), substr(charset, 1, %[2]d),
		substr(encoding, 1, %[2]d), substr(disposition, 1, %[2]d), substr(filename, 1, %[3]d),
		CASE WHEN octet_length(content_id) > %[3]d THEN '' ELSE content_id END, size, is_body, is_attachment
	FROM parts WHERE msg_id = ? ORDER BY is_body DESC, is_attachment DESC, rowid LIMIT %[1]d`,
	provider.MaxParts, provider.MaxTokenChars, provider.MaxIDBytes)

// MessageParts reads a message's MIME parts as BODYSTRUCTURE described them,
// in IMAP section order (1, 1.1, 1.2, 2, 10).
func (s *Store) MessageParts(ctx context.Context, id int64) ([]provider.PartInfo, error) {
	rows, err := s.r.QueryContext(ctx, partsQuery, id)
	if err != nil {
		return nil, fmt.Errorf("store: read parts: %w", err)
	}
	//nolint:errcheck // read to the end below
	defer func() { _ = rows.Close() }()
	out := []provider.PartInfo{}
	for rows.Next() {
		var (
			p               provider.PartInfo
			path, charset   string
			isBody, isAttch int
		)
		if err := rows.Scan(&path, &p.MIMEType, &charset, &p.Encoding, &p.Disposition, &p.Filename,
			&p.ContentID, &p.Size, &isBody, &isAttch); err != nil {
			return nil, fmt.Errorf("store: read parts: %w", err)
		}
		parsed, ok := ParsePartPath(path)
		if !ok {
			// Written by the index from a provider path, so this cannot
			// happen; a row that does is skipped, not served.
			continue
		}
		p.Path = parsed
		if charset != "" {
			p.Params = map[string]string{"charset": charset}
		}
		p.IsBody, p.IsAttachment = isBody != 0, isAttch != 0
		out = append(out, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: read parts: %w", err)
	}
	sortParts(out)
	return out, nil
}

// ParsePartPath reads an IMAP section path such as "1.2": numbers from 1,
// separated by dots.
func ParsePartPath(s string) ([]int, bool) {
	if s == "" || len(s) > 256 {
		return nil, false
	}
	fields := strings.Split(s, ".")
	if len(fields) > provider.MaxPartDepth {
		return nil, false
	}
	out := make([]int, 0, len(fields))
	for _, f := range fields {
		if f == "" || len(f) > 6 || f[0] == '0' {
			return nil, false
		}
		n, err := strconv.Atoi(f)
		if err != nil || n < 1 {
			return nil, false
		}
		out = append(out, n)
	}
	return out, true
}

func sortParts(parts []provider.PartInfo) {
	slices.SortFunc(parts, func(a, b provider.PartInfo) int { return slices.Compare(a.Path, b.Path) })
}

// CopyCounts says, for each row, how many other live rows of the same
// message the account holds: the other Gmail labels it carries, or the same
// message filed twice. One query for a whole page.
func (s *Store) CopyCounts(ctx context.Context, ids []int64) (map[int64]int, error) {
	out := make(map[int64]int, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	//nolint:gosec // G202: only placeholders are interpolated
	rows, err := s.r.QueryContext(ctx, `SELECT m.id, (SELECT count(*) FROM messages c
			WHERE c.account_id = m.account_id AND c.group_key = m.group_key
			  AND c.vanished_at = 0 AND c.stale = 0 AND c.id <> m.id)
		FROM messages m WHERE m.id IN (`+placeholders(len(ids))+`)`, args...)
	if err != nil {
		return nil, fmt.Errorf("store: count copies: %w", err)
	}
	//nolint:errcheck // read to the end below
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id int64
		var n int
		if err := rows.Scan(&id, &n); err != nil {
			return nil, fmt.Errorf("store: count copies: %w", err)
		}
		out[id] = n
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: count copies: %w", err)
	}
	return out, nil
}

// sentRecipientsQuery reads whom the newest messages of an account's Sent
// folder went to. The folder is a subquery, not a join, so that its rows come
// off messages_folder_date already in order and the limit stops the read: an
// account has one Sent folder at most (folders_role_unique).
//
// A Gmail Sent copy may be a group's other row (dup_of), and a row a
// UIDVALIDITY resync has marked stale still says whom it went to: only its UID
// is out of date, which nothing here uses. Both are read, or a person's
// suggestions would thin out for as long as a resync takes, and on a paused
// mailbox until its resume.
var sentRecipientsQuery = fmt.Sprintf(`SELECT %s, %s FROM messages m
	WHERE folder_id = (SELECT id FROM folders WHERE account_id = ? AND role = 'sent')
	  AND vanished_at = 0
	ORDER BY internal_date DESC, id DESC LIMIT ?`, storedList("to_json"), storedList("cc_json"))

// Correspondents is the people a mailbox writes to, for suggesting them while
// someone addresses a message: whoever is in To and Cc of the live messages in
// its Sent folder, the most recently written to first, and within one message
// in the order of its headers, To before Cc. Each address is there once,
// compared lowercased, spelled as the newest message that has it spells it and
// named as the newest that names it does ("" when none does). It names at most
// MaxCorrespondents, from the newest MaxSentRead messages, and none where the
// index has no Sent folder.
//
// Bcc is never read: a blind copy was meant to be seen by nobody else, and a
// team shares its mailbox.
//
// The rows are read one at a time and only the answer is kept, so a message to
// thousands of people costs its own row and no more. It reads maxSentBytes of
// them in all, and answers with the ones it found by then.
func (s *Store) Correspondents(ctx context.Context, accountID string) ([]provider.Address, error) {
	rows, err := s.r.QueryContext(ctx, sentRecipientsQuery, accountID, MaxSentRead)
	if err != nil {
		return nil, fmt.Errorf("store: read correspondents: %w", err)
	}
	//nolint:errcheck // read until no row left can change the answer
	defer func() { _ = rows.Close() }()
	var (
		out     = []provider.Address{}
		at      = map[string]int{} // an address, lowercased: its place in out
		unnamed int                // how many of out have no name yet
		read    int
	)
	for read < maxSentBytes && rows.Next() {
		var to, cc string
		if err := rows.Scan(&to, &cc); err != nil {
			return nil, fmt.Errorf("store: read correspondents: %w", err)
		}
		read += len(to) + len(cc)
		room := provider.MaxAddressBytes
		for _, a := range slices.Concat(addressList(to, provider.MaxAddresses, &room),
			addressList(cc, provider.MaxAddresses, &room)) {
			if !strings.Contains(a.Email, "@") {
				// A group's own name, or an address the server could not
				// read: nobody to write to, and it takes nobody's place.
				continue
			}
			if strings.TrimSpace(a.Name) == "" {
				a.Name = "" // blanks name nobody
			}
			key := strings.ToLower(a.Email)
			i, known := at[key]
			switch {
			case !known && len(out) < MaxCorrespondents:
				at[key] = len(out)
				out = append(out, a)
				if a.Name == "" {
					unnamed++
				}
			case known && out[i].Name == "" && a.Name != "":
				out[i].Name = a.Name
				unnamed--
			}
		}
		if len(out) == MaxCorrespondents && unnamed == 0 {
			// Full, and everyone named: an older message adds nothing.
			break
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: read correspondents: %w", err)
	}
	return out, nil
}

// FolderByID reads one folder of the index, whichever account it belongs to.
// The caller checks that its account is one the reader may see.
func (s *Store) FolderByID(ctx context.Context, id int64) (Folder, error) {
	f, err := scanFolder(s.r.QueryRowContext(ctx, `SELECT `+folderColumns+` FROM folders WHERE id = ?`, id))
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return Folder{}, ErrNoFolder
	case err != nil:
		return Folder{}, fmt.Errorf("store: read folder: %w", err)
	}
	return f, nil
}

// MatchQuery turns what a person typed into a full-text expression over the
// three indexed columns — subject, sender, recipients — that means only
// "these words": every word is quoted, so nothing typed can be an FTS5
// operator (AND, OR, NOT, NEAR, a column filter, ^, *, parentheses), and the
// last word matches as a prefix, so a search narrows while it is typed.
//
// Words with no letter or digit are dropped; none left is "" (no text
// filter). Text past MaxMatchRunes or MaxMatchTerms words is ErrBadMatch
// rather than cut: a search that silently ignored part of what was asked
// for would show more than asked.
func MatchQuery(input string) (string, error) {
	if n := len([]rune(input)); n > MaxMatchRunes {
		return "", fmt.Errorf("%w: %d characters, at most %d", ErrBadMatch, n, MaxMatchRunes)
	}
	clean := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return ' '
		}
		return r
	}, input)
	var words []string
	for _, word := range strings.Fields(clean) {
		if strings.IndexFunc(word, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsNumber(r) }) >= 0 {
			words = append(words, word)
		}
	}
	if len(words) > MaxMatchTerms {
		return "", fmt.Errorf("%w: %d words, at most %d", ErrBadMatch, len(words), MaxMatchTerms)
	}
	if len(words) == 0 {
		return "", nil
	}
	last := len(words) - 1
	start, prefix := stillTyped(words[last])
	if prefix {
		words[last] = start
	}
	for i, word := range words {
		words[i] = `"` + strings.ReplaceAll(word, `"`, `""`) + `"`
	}
	if prefix {
		words[last] += "*"
	}
	return "{subject from_text to_text} : (" + strings.Join(words, " ") + ")", nil
}

// minPrefix is how many characters of a word say what else it may be. Fewer
// begin a good part of all the words there are, in every mailbox, and FTS5
// gathers each place one of them is in before it answers.
const minPrefix = 3

// stillTyped says whether the last word of a search is matched by how it
// begins, and then what of it is: what follows its last letter or digit is left
// out. Otherwise it is matched whole.
//
// What counts is the last token the index makes of it ("ana@example" ends in
// "example"), since that is what FTS5 takes as the prefix. One shorter than
// minPrefix is one only outside the alphabets: in Chinese, Japanese or Korean a
// character or two are a word, and the tokenizer (unicode61) makes one token of
// everything up to the next space or mark, so that a word is found there only by
// how its token begins; in Thai or Hindi it ends a token at every vowel sign.
func stillTyped(word string) (string, bool) {
	runes := []rune(word)
	end := len(runes)
	for end > 0 && !inToken(runes[end-1]) {
		end--
	}
	n := 0
	for i := end - 1; i >= 0; i-- {
		switch r := runes[i]; {
		case unicode.Is(foldedMarks, r):
		case !inToken(r):
			return "", false
		case !unicode.In(r, alphabets...):
			return string(runes[:end]), true
		default:
			if n++; n == minPrefix {
				return string(runes[:end]), true
			}
		}
	}
	return "", false
}

// alphabets are the scripts whose words are written apart, a letter for each
// sound. Common has the digits.
var alphabets = []*unicode.RangeTable{
	unicode.Latin, unicode.Greek, unicode.Cyrillic, unicode.Armenian, unicode.Georgian, unicode.Hebrew,
	unicode.Arabic, unicode.Common,
}

// inToken reports whether the index's tokenizer keeps r in a token: letters,
// numbers and private characters, but for the few that became letters after its
// tables were made. What it knows and Go does not call a letter is left out, so
// that a token is never thought longer than it is.
func inToken(r rune) bool {
	return (unicode.IsLetter(r) || unicode.IsNumber(r) || unicode.Is(unicode.Co, r)) && !unicode.Is(lettersSince, r)
}

// foldedMarks are the accents written after their letter that the tokenizer
// takes away without ending the token.
var foldedMarks = &unicode.RangeTable{R16: []unicode.Range16{
	{Lo: 0x0300, Hi: 0x0304, Stride: 1}, {Lo: 0x0306, Hi: 0x030c, Stride: 1}, {Lo: 0x030f, Hi: 0x0311, Stride: 2},
	{Lo: 0x031b, Hi: 0x031b, Stride: 1}, {Lo: 0x0323, Hi: 0x0328, Stride: 1}, {Lo: 0x032d, Hi: 0x032e, Stride: 1},
	{Lo: 0x0330, Hi: 0x0331, Stride: 1},
}}

// lettersSince are the letters the tokenizer's tables have as marks.
var lettersSince = &unicode.RangeTable{R16: []unicode.Range16{
	{Lo: 0x19b0, Hi: 0x19c0, Stride: 1}, {Lo: 0x19c8, Hi: 0x19c9, Stride: 1}, {Lo: 0x1cf2, Hi: 0x1cf3, Stride: 1},
}}

// escapeLike makes s match itself in a LIKE with ESCAPE '\'.
func escapeLike(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}

func placeholders(n int) string {
	if n <= 0 {
		return ""
	}
	return strings.Repeat("?, ", n-1) + "?"
}

func anys(values []string) []any {
	out := make([]any, len(values))
	for i, v := range values {
		out[i] = v
	}
	return out
}
