package store

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/emersion/go-imap/v2"

	"github.com/thehappieco/mailie/internal/events"
	"github.com/thehappieco/mailie/internal/provider"
)

// The message index: metadata only. Phase 2 stores the envelope, INTERNALDATE,
// size, flags, modseq and the BODYSTRUCTURE's parts — never a body, never an
// attachment's bytes. body_text and snippet stay empty; the full-text index
// covers subject, sender and recipients.
//
// Every write here runs inside a transaction the caller owns, begins by
// checking that the account may still be synced (RequireSyncEligibleTx), and
// journals the events it decides on in that same transaction. The caller
// publishes them once the transaction has committed.

// RowsAtOnce is how many rows of a folder one transaction marks, deletes or
// rewrites where a server decides how many there are: there is one writer, and
// everybody else's writes wait for as long as a transaction takes, some forty
// milliseconds for this many flags and a few times that for as many deletions.
const RowsAtOnce = 250

// ErrUIDValidityMismatch is a batch computed under a UIDVALIDITY the folder no
// longer has: the folder was resynced (or never recorded one) in between, and
// applying it would attach rows to UIDs that now mean other messages.
var ErrUIDValidityMismatch = errors.New("store: the batch's UIDVALIDITY is not the folder's")

// ApplyMode decides what inserted rows announce.
type ApplyMode int

const (
	// ApplyLive is an incremental pass. An inserted row is message.new or a
	// copy appearing (message.moved{new_copy}), decided by folder class.
	ApplyLive ApplyMode = iota
	// ApplyQuiet announces nothing per message: the initial backfill, and
	// gaps the expunge diff finds below the newest UID already seen.
	ApplyQuiet
	// ApplyResync is a UIDVALIDITY resync in place: rows marked stale by
	// BeginResync are claimed by their new UIDs silently; an unclaimed row is
	// inserted, and announced only if it is newer than the folder's last
	// completed sync.
	ApplyResync
)

// SummaryBatch is one FETCH worth of summaries for one folder.
type SummaryBatch struct {
	AccountID   string
	FolderID    int64
	UIDValidity uint32
	Mode        ApplyMode
	Summaries   []provider.Summary
	// Reclaim maps a summary's UID to the row, in this folder, whose UID the
	// server reassigned — Exchange does this — as the caller confirmed: the
	// old UID no longer exists on the server (see ReclaimCandidates). The row
	// keeps its id, and nothing is announced.
	Reclaim map[imap.UID]int64
	// BackfillCursor, when set, marks this as an initial-sync batch: it is
	// written as the folder's resume point in the same transaction, and the
	// rows inserted count towards the folder's initial progress.
	BackfillCursor *imap.UID
	// ClaimOnly are UIDs a resync fetched only to find rows the index already
	// held: outside the folder's initial window, they may claim a stale row
	// but are never inserted. A resync must not widen what is kept.
	ClaimOnly map[imap.UID]bool
	// ActionMark is what Store.ActionMark said before the summaries were
	// fetched. A row whose flags an action set after it keeps them: the
	// summary was read before that change. Zero is an answer of unknown age,
	// older than any action.
	ActionMark uint64
	Now        time.Time
}

// ApplyResult is what a batch did.
type ApplyResult struct {
	Inserted  int
	Updated   int // already indexed under this UID: flags and modseq refreshed
	Reclaimed int // a row followed its message to a reassigned UID
	Claimed   int // a stale row found its message's new UID during a resync
	// Skipped are ClaimOnly summaries that claimed nothing: not stored.
	Skipped int
	// Moved are summaries of UIDs a person moved out of this folder since
	// the pass fetched them (moves.go): not stored, or the row would be back
	// where it was.
	Moved int
	// Older are summaries of rows whose flags an action set after they were
	// read (SummaryBatch.ActionMark): left as the action recorded them.
	Older int
	// MaxUID is the highest UID in the batch; the folder's max_seen_uid has
	// been raised to at least this.
	MaxUID imap.UID
	// Events were journaled in the transaction; publish them after it commits.
	Events []events.Event
}

// GroupKey is a message's logical identity within an account: its Message-ID
// when it has a usable one, and otherwise a hash of what a person would
// recognise it by. Gmail shows one message once per label, and every copy
// shares this.
func GroupKey(messageID, subject, fromAddr string, internalDate int64) string {
	if strings.Contains(messageID, "@") {
		return "mid:" + messageID
	}
	sum := sha256.Sum256([]byte(subject + "|" + fromAddr + "|" + strconv.FormatInt(internalDate, 10)))
	return "h:" + hex.EncodeToString(sum[:])
}

// BareID strips the angle brackets and whitespace from an RFC 5322 id. Ids are
// stored bare; the brackets are added in exactly one place, when a message is
// built.
func BareID(id string) string {
	return strings.TrimSpace(strings.Trim(strings.TrimSpace(id), "<>"))
}

// meta is a summary flattened into the columns it is stored as.
type meta struct {
	uid          imap.UID
	modseq       int64
	messageID    string
	groupKey     string
	inReplyTo    string
	references   string
	subject      string
	fromJSON     string
	toJSON       string
	ccJSON       string
	bccJSON      string
	replyToJSON  string
	from         *provider.Address
	fromAddr     string
	fromText     string
	toText       string
	date         int64
	internalDate int64
	size         int64
	flags        []string
	hasAttach    bool
	parts        []provider.PartInfo
}

func (m meta) flagsJSON() string { return mustJSON(m.flags) }

func normalize(sum provider.Summary, now time.Time) meta {
	m := meta{
		uid:    sum.UID,
		modseq: clampInt64(sum.ModSeq),
		size:   sum.Size,
		flags:  NormalizeFlags(sum.Flags),
		parts:  sum.Parts,
	}
	var from, to, cc, bcc, replyTo []provider.Address
	if env := sum.Envelope; env != nil {
		m.messageID = BareID(env.MessageID)
		ids := make([]string, 0, len(env.InReplyTo))
		for _, id := range env.InReplyTo {
			if id = BareID(id); id != "" {
				ids = append(ids, id)
			}
		}
		m.inReplyTo = strings.Join(ids, " ")
		m.subject = env.Subject
		from, to, cc = addresses(env.From), addresses(env.To), addresses(env.Cc)
		bcc, replyTo = addresses(env.Bcc), addresses(env.ReplyTo)
		m.date = UsableDate(env.Date.Unix())
	}
	refs := make([]string, 0, len(sum.References))
	for _, id := range sum.References {
		if id = BareID(id); id != "" {
			refs = append(refs, id)
		}
	}
	m.references = mustJSON(refs)
	m.fromJSON, m.toJSON, m.ccJSON = mustJSON(from), mustJSON(to), mustJSON(cc)
	m.bccJSON, m.replyToJSON = mustJSON(bcc), mustJSON(replyTo)
	if len(from) > 0 {
		first := from[0]
		m.from = &first
		m.fromAddr = strings.ToLower(first.Email)
	}
	m.fromText = addressText(from)
	m.toText = addressText(append(append(append([]provider.Address{}, to...), cc...), bcc...))

	switch {
	case !sum.InternalDate.IsZero():
		m.internalDate = sum.InternalDate.Unix()
	case m.date != 0 && m.date <= now.Unix():
		// Not one ahead of now: the listing is ordered by it, and the message
		// would stay above everybody else's until then.
		m.internalDate = m.date
	default:
		m.internalDate = now.Unix()
	}
	for _, p := range sum.Parts {
		if p.IsAttachment {
			m.hasAttach = true
			break
		}
	}
	m.groupKey = GroupKey(m.messageID, m.subject, m.fromAddr, m.internalDate)
	return m
}

// lastDate is the end of the year 9999, the last one a date is written with.
const lastDate = 253402300799

// UsableDate is a date in unix seconds as an answer gives it: itself, or 0 for
// one before 1970 or after the year 9999, which counts as none. Whoever wrote a
// message chose its date, and one that a page or a tool cannot write or read
// would take the message out of its list, or the whole list with it.
func UsableDate(seconds int64) int64 {
	if seconds < 0 || seconds > lastDate {
		return 0
	}
	return seconds
}

func addresses(in []imap.Address) []provider.Address {
	out := make([]provider.Address, 0, len(in))
	for _, a := range in {
		if a.IsGroupStart() || a.IsGroupEnd() {
			continue
		}
		email := a.Addr()
		if email == "" && a.Name == "" {
			continue
		}
		out = append(out, provider.Address{Name: a.Name, Email: email})
	}
	return out
}

// addressText is what the full-text index sees for a list of addresses: names
// and addresses both, so a search finds a person by either. The first ones,
// as many as provider.MaxSearchedBytes has room for; the message itself keeps
// the others. Where there is no room for all, a name is its first
// longListName characters and an address its first longListAddress, so that
// long ones leave room for the people after.
func addressText(list []provider.Address) string {
	one := func(a provider.Address) string { return strings.TrimSpace(a.Name + " " + a.Email) }
	size := 0
	for _, a := range list {
		size += len(one(a)) + len(", ")
	}
	var text strings.Builder
	for i, a := range list {
		if size > provider.MaxSearchedBytes {
			a.Name, a.Email = firstRunes(a.Name, longListName), firstRunes(a.Email, longListAddress)
		}
		next := one(a)
		if i > 0 {
			next = ", " + next
		}
		if text.Len()+len(next) > provider.MaxSearchedBytes {
			break
		}
		text.WriteString(next)
	}
	return text.String()
}

// What a search finds of a name and of an address in a list of more people
// than it looks through.
const (
	longListName    = 64
	longListAddress = 128
)

// firstRunes is the first n characters of s.
func firstRunes(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}

// recentFlag is \Recent, which is not a property of the message but of the
// session that happened to see it first: the server hands it to one
// connection and the next sees it cleared. Stored, it would flip on every
// reading from another connection and announce a flag change nobody made.
const recentFlag = `\recent`

// NormalizeFlags lowercases, deduplicates and sorts flags, so the same set
// compares equal whichever command read it and whichever server sent it, and
// drops \Recent, which belongs to a session rather than to the message.
func NormalizeFlags(flags []imap.Flag) []string {
	out := make([]string, 0, len(flags))
	seen := map[string]bool{}
	for _, f := range flags {
		v := strings.ToLower(strings.TrimSpace(string(f)))
		if v == "" || v == recentFlag || seen[v] {
			continue
		}
		seen[v] = true
		out = append(out, v)
	}
	sort.Strings(out)
	return out
}

type flagBits struct{ seen, flagged, answered, draft, deleted int }

func bitsOf(flags []string) flagBits {
	var b flagBits
	for _, f := range flags {
		switch f {
		case `\seen`:
			b.seen = 1
		case `\flagged`:
			b.flagged = 1
		case `\answered`:
			b.answered = 1
		case `\draft`:
			b.draft = 1
		case `\deleted`:
			b.deleted = 1
		}
	}
	return b
}

// row is the part of a stored message the engine reasons about.
type row struct {
	id           int64
	folderID     int64
	uidvalidity  uint32
	uid          imap.UID
	modseq       int64
	messageID    string
	groupKey     string
	flags        []string
	vanishedAt   int64
	stale        bool
	internalDate int64
	size         int64
}

const rowColumns = `id, folder_id, uidvalidity, uid, modseq, message_id, group_key, flags_json, vanished_at, stale,
	internal_date, size`

func scanRow(sc interface{ Scan(...any) error }) (row, error) {
	var (
		r     row
		flags string
		stale int
	)
	if err := sc.Scan(&r.id, &r.folderID, &r.uidvalidity, &r.uid, &r.modseq, &r.messageID, &r.groupKey,
		&flags, &r.vanishedAt, &stale, &r.internalDate, &r.size); err != nil {
		return row{}, err
	}
	r.stale = stale != 0
	if err := json.Unmarshal([]byte(flags), &r.flags); err != nil {
		r.flags = nil
	}
	if r.flags == nil {
		r.flags = []string{}
	}
	return r, nil
}

func loadRows(ctx context.Context, q querier, query string, args ...any) ([]row, error) {
	rs, err := q.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("store: read messages: %w", err)
	}
	//nolint:errcheck // read to the end below
	defer func() { _ = rs.Close() }()
	var out []row
	for rs.Next() {
		r, err := scanRow(rs)
		if err != nil {
			return nil, fmt.Errorf("store: read messages: %w", err)
		}
		out = append(out, r)
	}
	if err := rs.Err(); err != nil {
		return nil, fmt.Errorf("store: read messages: %w", err)
	}
	return out, nil
}

func loadRow(ctx context.Context, q querier, query string, args ...any) (row, bool, error) {
	return rowFrom(q.QueryRowContext(ctx, query, args...))
}

func rowFrom(found *sql.Row) (row, bool, error) {
	r, err := scanRow(found)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return row{}, false, nil
	case err != nil:
		return row{}, false, fmt.Errorf("store: read message: %w", err)
	}
	return r, true, nil
}

// indexFolder reads the folder a batch writes to and checks it belongs to the
// account and carries the batch's UIDVALIDITY.
func indexFolder(ctx context.Context, tx *sql.Tx, accountID string, folderID int64, uidvalidity uint32) (Folder, error) {
	f, err := folderOn(ctx, tx, accountID, folderID)
	if err != nil {
		return Folder{}, err
	}
	if f.UIDValidity != uidvalidity {
		return Folder{}, fmt.Errorf("%w: folder %d has %d, batch has %d", ErrUIDValidityMismatch, folderID, f.UIDValidity, uidvalidity)
	}
	return f, nil
}

// ApplySummaries writes one batch of summaries into the index, inside the
// caller's transaction, and decides — in that transaction — what each one
// announces.
//
// Per summary, in order:
//
//  1. Already indexed under this UID: flags and modseq are refreshed, and a
//     tombstone is lifted (the server says the message is there).
//  2. A confirmed reclaim (Reclaim): the row whose UID the server reassigned
//     moves to the new UID, keeping its id. Nothing is announced.
//  3. During a resync: a stale row with the same Message-ID (or, without one,
//     the same group key), INTERNALDATE and size is claimed by the new UID.
//     Nothing is announced.
//  4. Otherwise the row is inserted, with its parts. On a live pass:
//     - into an inbox: message.new if no inbox held the message yet — a Gmail
//     label synced first must not hide the arrival — else a copy appearing;
//     - into a folder with no role (a Gmail label, a person's folder):
//     message.new if no folder held it yet, else a copy appearing;
//     - anywhere else (sent, drafts, trash, junk, archive): never new, only
//     a copy appearing.
//     The first live row of a group is its primary; the others point at it.
//
// A flag change on an existing row is message.flags. ApplyQuiet announces
// nothing per message. The folder's max_seen_uid is raised to the batch's
// highest UID, never lowered: deleting the newest message must not make the
// next pass fetch old mail as new.
func (s *Store) ApplySummaries(ctx context.Context, tx *sql.Tx, b SummaryBatch) (ApplyResult, error) {
	if err := s.RequireSyncEligibleTx(ctx, tx, b.AccountID); err != nil {
		return ApplyResult{}, err
	}
	folder, err := indexFolder(ctx, tx, b.AccountID, b.FolderID, b.UIDValidity)
	if err != nil {
		return ApplyResult{}, err
	}
	now := b.Now
	if now.IsZero() {
		now = s.now()
	}
	var (
		res     ApplyResult
		evs     []events.Event
		claimed = map[int64]bool{}
		after   = map[alike]int64{} // the last stale row claimed by one of these
		settle  = map[string]bool{}
		rows    = newRowWriter(tx)
	)
	defer rows.close()
	announce := func(t events.Type, payload any) error {
		ev, err := events.New(t, b.AccountID, now, payload)
		if err != nil {
			return err
		}
		evs = append(evs, ev)
		return nil
	}

	for _, sum := range b.Summaries {
		if sum.UID == 0 {
			continue
		}
		if s.moves.isGone(folder.ID, b.UIDValidity, sum.UID, s.now()) {
			res.Moved++
			continue
		}
		m := normalize(sum, now)
		if m.uid > res.MaxUID {
			res.MaxUID = m.uid
		}

		// 1. Already indexed under this UID.
		existing, found, err := loadRow(ctx, tx, `SELECT `+rowColumns+` FROM messages
			WHERE folder_id = ? AND uidvalidity = ? AND uid = ?`, folder.ID, b.UIDValidity, uint32(m.uid))
		if err != nil {
			return ApplyResult{}, err
		}
		if found && staleModSeq(m.modseq, existing.modseq) {
			// Read before a change the index already has — a person's STORE
			// echoed a newer modification sequence meanwhile.
			res.Updated++
			continue
		}
		if found && s.moves.flagsNewer(existing.id, b.ActionMark, m.modseq, s.now()) {
			// Read before a person's action set the row's flags, where no
			// modification sequence can say so: without CONDSTORE, or a Gmail
			// label copy the action reached without its new one.
			res.Older++
			continue
		}
		if found {
			changed, err := rows.refreshRow(ctx, existing, m, now, nil)
			if err != nil {
				return ApplyResult{}, err
			}
			if changed && b.Mode != ApplyQuiet {
				if err := announce(events.TypeMessageFlags, flagsPayload(b.AccountID, existing.id, folder.ID, m.flags)); err != nil {
					return ApplyResult{}, err
				}
			}
			if existing.vanishedAt != 0 {
				settle[existing.groupKey] = true
			}
			res.Updated++
			continue
		}

		// 2. A UID the server reassigned, confirmed by the caller.
		if rowID, ok := b.Reclaim[m.uid]; ok && !claimed[rowID] && m.messageID != "" {
			old, found, err := loadRow(ctx, tx, `SELECT `+rowColumns+` FROM messages
				WHERE id = ? AND folder_id = ? AND uidvalidity = ? AND message_id = ? AND stale = 0`,
				rowID, folder.ID, b.UIDValidity, m.messageID)
			if err != nil {
				return ApplyResult{}, err
			}
			if found {
				claimed[rowID] = true
				uid := m.uid
				changed, err := rows.refreshRow(ctx, old, m, now, &rowMove{uidvalidity: b.UIDValidity, uid: uid})
				if err != nil {
					return ApplyResult{}, err
				}
				if changed && b.Mode != ApplyQuiet {
					if err := announce(events.TypeMessageFlags, flagsPayload(b.AccountID, old.id, folder.ID, m.flags)); err != nil {
						return ApplyResult{}, err
					}
				}
				settle[old.groupKey] = true
				res.Reclaimed++
				continue
			}
		}

		// 3. A stale row from before a UIDVALIDITY change.
		if b.Mode == ApplyResync {
			var (
				stale row
				found bool
			)
			same := alike{m.messageID, m.groupKey, m.internalDate, m.size}
			if m.messageID != "" {
				stale, found, err = rows.load(ctx, claimByIDSQL, folder.ID, m.messageID, m.internalDate, m.size, after[same])
			} else {
				stale, found, err = rows.load(ctx, claimByGroupSQL, b.AccountID, folder.ID, m.groupKey, m.internalDate, m.size, after[same])
			}
			if err != nil {
				return ApplyResult{}, err
			}
			if after[same] = math.MaxInt64; found {
				after[same] = stale.id
				changed, err := rows.refreshRow(ctx, stale, m, now, &rowMove{uidvalidity: b.UIDValidity, uid: m.uid})
				if err != nil {
					return ApplyResult{}, err
				}
				if changed {
					if err := announce(events.TypeMessageFlags, flagsPayload(b.AccountID, stale.id, folder.ID, m.flags)); err != nil {
						return ApplyResult{}, err
					}
				}
				settle[stale.groupKey] = true
				res.Claimed++
				continue
			}
		}

		// 4. A row the index has never held — unless it is outside the
		// window, and only here to claim one.
		if b.ClaimOnly[m.uid] {
			res.Skipped++
			continue
		}
		groupKey := m.groupKey
		groupLive, groupVanished, inboxLive, err := groupCopies(ctx, tx, b.AccountID, groupKey)
		if err != nil {
			return ApplyResult{}, err
		}
		if groupLive+groupVanished >= mostCopies {
			m.groupKey = fmt.Sprintf("%s#%d:%d:%d", groupKey, folder.ID, b.UIDValidity, uint32(m.uid))
			groupLive, groupVanished, inboxLive = 0, 0, 0
		}
		id, err := rows.insertRow(ctx, b.AccountID, folder.ID, b.UIDValidity, m, now)
		if err != nil {
			return ApplyResult{}, err
		}
		res.Inserted++
		primary, _, err := rows.settleGroup(ctx, b.AccountID, m.groupKey)
		if err != nil {
			return ApplyResult{}, err
		}
		delete(settle, m.groupKey)
		if folder.Role == provider.RoleSent && m.messageID != "" {
			// The copy of a message whose submission ended unknown: the
			// provider filed it, so the server took it.
			sent, err := reconcileSendsTx(ctx, tx, b.AccountID, m.messageID, now)
			if err != nil {
				return ApplyResult{}, err
			}
			evs = append(evs, sent...)
		}

		switch {
		case b.Mode == ApplyQuiet:
			continue
		case b.Mode == ApplyResync && m.internalDate <= unixOrZero(folder.LastSyncedAt):
			// Older than what the folder had already seen: a message the
			// resync could not match to its old row, not new mail.
			continue
		}
		isNew, firstInbox := false, false
		switch folder.Role {
		case provider.RoleInbox:
			isNew, firstInbox = inboxLive == 0, inboxLive == 0
		case provider.RoleNone:
			// Mail a filter filed under a label or a person's folder — or old
			// mail moved or labelled there, which keeps its INTERNALDATE (RFC
			// 3501, RFC 6851). A copy the diff has only tombstoned is still a
			// copy: the message moved here from it.
			isNew = groupLive == 0 && groupVanished == 0 && arrivedSince(m.internalDate, folder.LastSyncedAt)
		}
		if isNew && s.moves.groupMoved(b.AccountID, groupKey, s.now()) {
			// A message a person just moved, found in its new folder before
			// the index followed it — or without a new UID to follow it by.
			isNew, firstInbox = false, false
		}
		if isNew {
			err = announce(events.TypeMessageNew, MessageNew{
				AccountID: b.AccountID, MessageID: id, FolderID: folder.ID, FolderRole: string(folder.Role),
				Subject: m.subject, From: m.from, InternalDate: UsableDate(m.internalDate),
				FirstCopy: groupLive == 0, FirstInboxCopy: firstInbox,
			})
		} else {
			to := folder.ID
			err = announce(events.TypeMessageMoved, MessageMoved{
				AccountID: b.AccountID, MessageID: id, FolderID: folder.ID, FolderRole: string(folder.Role),
				NewCopy: true, To: &to, PrimaryID: primary,
			})
		}
		if err != nil {
			return ApplyResult{}, err
		}
	}

	for key := range settle {
		if _, _, err := rows.settleGroup(ctx, b.AccountID, key); err != nil {
			return ApplyResult{}, err
		}
	}

	update := FolderSync{}
	if res.MaxUID != 0 {
		update.MaxSeenUID = &res.MaxUID
	}
	if b.BackfillCursor != nil {
		update.BackfillCursor = b.BackfillCursor
		fetched := folder.InitialFetched + res.Inserted
		update.InitialFetched = &fetched
	}
	if err := UpdateFolderSync(ctx, tx, folder.ID, update); err != nil {
		return ApplyResult{}, err
	}
	if res.Events, err = journal(ctx, s, tx, evs); err != nil {
		return ApplyResult{}, err
	}
	return res, nil
}

// rowMove is a row changing physical identity: a reclaimed UID, or a stale
// row claimed by a resync.
type rowMove struct {
	uidvalidity uint32
	uid         imap.UID
}

// refreshRow updates an existing row from a fresh summary or flag fetch and
// reports whether its flags changed. It always lifts a tombstone and a stale
// mark: the server has just shown the message exists.
func (w *rowWriter) refreshRow(ctx context.Context, r row, m meta, now time.Time, move *rowMove) (bool, error) {
	changed := !equalStrings(r.flags, m.flags)
	bits := bitsOf(m.flags)
	uidvalidity, uid := r.uidvalidity, r.uid
	if move != nil {
		uidvalidity, uid = move.uidvalidity, move.uid
	}
	modseq := m.modseq
	if modseq == 0 {
		modseq = r.modseq
	}
	_, err := w.exec(ctx, refreshRowSQL, uidvalidity, uint32(uid), modseq, m.flagsJSON(),
		bits.seen, bits.flagged, bits.answered, bits.draft, bits.deleted, now.Unix(), r.id)
	if err != nil {
		return false, fmt.Errorf("store: update message: %w", err)
	}
	return changed, nil
}

// rowWriter writes the index's rows through statements it prepares once,
// on first use, in the caller's transaction, which closes them with it.
// SQLite compiles the triggers a statement fires each time it prepares it —
// migration 0030's usage totals among them, each spelling a whole row's
// bytes — so a batch that prepared its INSERT, UPDATE or DELETE again for
// every row it wrote spent most of its time compiling the same programs,
// holding the single writer meanwhile: a mass flag change, a mass delete,
// a resync. Every statement a batch runs once per row of messages, parts or
// folders goes through one, shared by everything the batch calls.
type rowWriter struct {
	tx    *sql.Tx
	stmts map[string]*sql.Stmt
}

func newRowWriter(tx *sql.Tx) *rowWriter { return &rowWriter{tx: tx, stmts: map[string]*sql.Stmt{}} }

// The statements a batch runs per row.
const (
	insertRowSQL = `INSERT INTO messages(account_id, folder_id, uidvalidity, uid, modseq,
		message_id, group_key, in_reply_to, references_json, subject, from_json, to_json, cc_json, bcc_json,
		reply_to_json, from_addr, from_text, to_text, date, internal_date, size, flags_json,
		seen, flagged, answered, draft, deleted, has_attachments, first_seen_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		RETURNING id`
	insertPartSQL = `INSERT OR IGNORE INTO parts(msg_id, path, mime_type, charset, encoding,
			disposition, filename, content_id, size, is_body, is_attachment) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`
	refreshRowSQL = `UPDATE messages SET uidvalidity = ?, uid = ?, modseq = ?, flags_json = ?,
		seen = ?, flagged = ?, answered = ?, draft = ?, deleted = ?, vanished_at = 0, stale = 0, updated_at = ?
		WHERE id = ?`
	reviveRowSQL    = `UPDATE messages SET vanished_at = 0, updated_at = ? WHERE id = ?`
	tombstoneRowSQL = `UPDATE messages SET vanished_at = ?, updated_at = ? WHERE id = ?`
	deleteRowSQL    = `DELETE FROM messages WHERE id = ?`
	primaryRowSQL   = `UPDATE messages SET dup_of = NULL WHERE id = ?`
	copyRowSQL      = `UPDATE messages SET dup_of = ? WHERE id = ?`
	moveRowSQL      = `UPDATE messages SET folder_id = ?, uidvalidity = ?, uid = ?, modseq = 0,
			vanished_at = 0, stale = 0, updated_at = ? WHERE id = ?`
	rowOfUIDSQL = `SELECT ` + rowColumns + ` FROM messages WHERE folder_id = ? AND uidvalidity = ? AND uid = ?`
)

// What finds a message under a UID it no longer has, asked for each one of a
// batch, two of them with the one writer held. SQLite has to be told which index
// is made for each: it takes messages_reclaim only where the query says itself
// that there is a Message-ID, and left to itself reads every row the folder has,
// or every one a resync is waiting on. A column behind a + is compared and never
// looked up by.
const (
	claimByIDSQL = `SELECT ` + rowColumns + ` FROM messages
		WHERE folder_id = ? AND message_id = ? AND message_id <> '' AND internal_date = ? AND size = ? AND +stale = 1
		  AND id > ? ORDER BY id LIMIT 1`
	claimByGroupSQL = `SELECT ` + rowColumns + ` FROM messages
		WHERE account_id = ? AND +folder_id = ? AND group_key = ? AND +internal_date = ? AND size = ? AND +stale = 1
		  AND id > ? ORDER BY id LIMIT 1`
	reclaimSQL = `SELECT ` + rowColumns + ` FROM messages
		WHERE folder_id = ? AND +uidvalidity = ? AND message_id = ? AND message_id <> '' AND internal_date = ? AND size = ?
		  AND uid <> ? AND +stale = 0 ORDER BY id LIMIT ?`
)

// alike is what a claim goes by. Any number of messages may be alike, and each
// claim of a batch begins after the row the last one like it took: from the first
// again, it would read past all of those that were claimed before.
type alike struct {
	messageID, groupKey string
	internalDate, size  int64
}

// prepared is query prepared in the writer's transaction, the first time
// only.
func (w *rowWriter) prepared(ctx context.Context, query string) (*sql.Stmt, error) {
	if stmt, ok := w.stmts[query]; ok {
		return stmt, nil
	}
	//nolint:sqlclosecheck // kept for the batch: closed by close, and with the transaction at the latest
	stmt, err := w.tx.PrepareContext(ctx, query)
	if err != nil {
		return nil, err
	}
	w.stmts[query] = stmt
	return stmt, nil
}

// exec runs query, prepared once, with args.
func (w *rowWriter) exec(ctx context.Context, query string, args ...any) (sql.Result, error) {
	//nolint:sqlclosecheck // the writer's: closed by its close
	stmt, err := w.prepared(ctx, query)
	if err != nil {
		return nil, err
	}
	return stmt.ExecContext(ctx, args...)
}

// load is loadRow with query, prepared once.
func (w *rowWriter) load(ctx context.Context, query string, args ...any) (row, bool, error) {
	//nolint:sqlclosecheck // the writer's: closed by its close
	stmt, err := w.prepared(ctx, query)
	if err != nil {
		return row{}, false, fmt.Errorf("store: read message: %w", err)
	}
	return rowFrom(stmt.QueryRowContext(ctx, args...))
}

// close closes what it prepared; the transaction's end would too.
func (w *rowWriter) close() {
	for _, stmt := range w.stmts {
		//nolint:errcheck // a statement of a transaction still open: nothing is lost
		_ = stmt.Close()
	}
	clear(w.stmts)
}

// insertRow indexes a message the index has never held, with its parts (a
// part listed twice under one path once), and returns its id.
func (w *rowWriter) insertRow(ctx context.Context, accountID string, folderID int64, uidvalidity uint32, m meta, now time.Time) (int64, error) {
	bits := bitsOf(m.flags)
	//nolint:sqlclosecheck // the writer's: closed by its close
	insert, err := w.prepared(ctx, insertRowSQL)
	if err != nil {
		return 0, fmt.Errorf("store: insert message: %w", err)
	}
	var id int64
	err = insert.QueryRowContext(ctx,
		accountID, folderID, uidvalidity, uint32(m.uid), m.modseq,
		m.messageID, m.groupKey, m.inReplyTo, m.references, m.subject, m.fromJSON, m.toJSON, m.ccJSON, m.bccJSON,
		m.replyToJSON, m.fromAddr, m.fromText, m.toText, m.date, m.internalDate, m.size, m.flagsJSON(),
		bits.seen, bits.flagged, bits.answered, bits.draft, bits.deleted, boolInt(m.hasAttach), now.Unix(), now.Unix(),
	).Scan(&id)
	if err != nil {
		return 0, fmt.Errorf("store: insert message: %w", err)
	}
	for _, p := range m.parts {
		path := p.PathString()
		if path == "" {
			continue
		}
		if _, err := w.exec(ctx, insertPartSQL,
			id, path, strings.ToLower(p.MIMEType), paramValue(p.Params, "charset"), strings.ToLower(p.Encoding),
			strings.ToLower(p.Disposition), p.Filename, BareID(p.ContentID), p.Size,
			boolInt(p.IsBody), boolInt(p.IsAttachment)); err != nil {
			return 0, fmt.Errorf("store: insert part: %w", err)
		}
	}
	return id, nil
}

func paramValue(params map[string]string, key string) string {
	for k, v := range params {
		if strings.EqualFold(k, key) {
			return v
		}
	}
	return ""
}

// mostCopies is how many rows are kept as copies of one message, which is more
// folders than anybody files one in. Each that comes or goes reads all of them,
// with the one writer held. One more is a message of its own: it is indexed,
// listed and announced as if its Message-ID were another.
const mostCopies = 100

// groupCopies counts the rows of a group in the account: those live, those
// tombstoned (gone from their folder at the last diff, not yet deleted), and
// the live ones in an inbox. It counts mostCopies of them at most.
func groupCopies(ctx context.Context, tx *sql.Tx, accountID, groupKey string) (live, vanished, inbox int, err error) {
	err = tx.QueryRowContext(ctx, `SELECT coalesce(sum(m.vanished_at = 0), 0), coalesce(sum(m.vanished_at <> 0), 0),
			coalesce(sum(m.vanished_at = 0 AND f.role = 'inbox'), 0)
		FROM (SELECT vanished_at, folder_id FROM messages WHERE account_id = ? AND group_key = ? LIMIT ?) m
		JOIN folders f ON f.id = m.folder_id`, accountID, groupKey, mostCopies).Scan(&live, &vanished, &inbox)
	if err != nil {
		return 0, 0, 0, fmt.Errorf("store: count a message's copies: %w", err)
	}
	return live, vanished, inbox, nil
}

// arrivalSkew is how far a server's clock may lag this one's before mail it
// received after a pass looks, by its INTERNALDATE, as if it came before.
const arrivalSkew = 2 * time.Minute

// arrivedSince reports whether a message's INTERNALDATE says it reached the
// server after the folder's last pass started — within arrivalSkew — or the
// folder has never finished one. A message that did not was moved or copied
// in: MOVE and COPY keep the INTERNALDATE, and so does a Gmail label added
// to old mail.
func arrivedSince(internalDate int64, lastPass time.Time) bool {
	return lastPass.IsZero() || internalDate > lastPass.Add(-arrivalSkew).Unix()
}

// settleGroup makes one row the group's primary and points the others at it,
// and returns the primary and how many live rows the group has.
//
// The primary is the oldest live row that no resync is waiting on; only when
// there is none does a stale row stand in, and only when nothing is live a
// tombstone. Listings show primaries that are live and not stale, so a group
// with such a copy must never be represented by one that has vanished — that
// would hide the message until the tombstone is swept — or by one waiting for
// its folder's resync, which would hide it for as long as the resync takes.
func (w *rowWriter) settleGroup(ctx context.Context, accountID, groupKey string) (primary int64, live int, err error) {
	members, err := groupMembers(ctx, w.tx, accountID, groupKey)
	if err != nil {
		return 0, 0, err
	}
	if len(members) == 0 {
		return 0, 0, nil
	}
	primary = members[0].id
	for i, m := range members {
		if m.vanished == 0 {
			live++
		}
		var err error
		switch {
		case i == 0 && m.dupOf.Valid:
			_, err = w.exec(ctx, primaryRowSQL, m.id)
		case i > 0 && (!m.dupOf.Valid || m.dupOf.Int64 != primary):
			_, err = w.exec(ctx, copyRowSQL, primary, m.id)
		}
		if err != nil {
			return 0, 0, fmt.Errorf("store: settle a message group: %w", err)
		}
	}
	return primary, live, nil
}

type groupMember struct {
	id       int64
	vanished int64
	dupOf    sql.NullInt64
}

// groupMembers lists a group's rows: live ones first, and of those the ones
// no resync is waiting on; oldest first within each.
func groupMembers(ctx context.Context, tx *sql.Tx, accountID, groupKey string) ([]groupMember, error) {
	rs, err := tx.QueryContext(ctx, `SELECT id, vanished_at, dup_of FROM messages
		WHERE account_id = ? AND group_key = ? ORDER BY vanished_at <> 0, stale <> 0, id`, accountID, groupKey)
	if err != nil {
		return nil, fmt.Errorf("store: read a message group: %w", err)
	}
	//nolint:errcheck // read to the end below
	defer func() { _ = rs.Close() }()
	var members []groupMember
	for rs.Next() {
		var m groupMember
		if err := rs.Scan(&m.id, &m.vanished, &m.dupOf); err != nil {
			return nil, fmt.Errorf("store: read a message group: %w", err)
		}
		members = append(members, m)
	}
	if err := rs.Err(); err != nil {
		return nil, fmt.Errorf("store: read a message group: %w", err)
	}
	return members, nil
}

// deleteRowsTx deletes rows and announces each: message.deleted when no live
// copy of the message is left in the account, a copy removed
// (message.moved{to: null}) when one is — or when the row's UID is one a
// person's move may have taken away (MayHaveMoved): the message left for
// another folder, it was not deleted. Groups are settled after, so the
// surviving copy becomes the primary.
func (s *Store) deleteRowsTx(ctx context.Context, w *rowWriter, accountID string, rows []row, folders map[int64]Folder, now time.Time) ([]events.Event, error) {
	if len(rows) == 0 {
		return nil, nil
	}
	for _, r := range rows {
		if _, err := w.exec(ctx, deleteRowSQL, r.id); err != nil {
			return nil, fmt.Errorf("store: delete message: %w", err)
		}
	}
	type outcome struct{ primary, live int64 }
	groups := map[string]outcome{}
	for _, r := range rows {
		if _, done := groups[r.groupKey]; done {
			continue
		}
		primary, live, err := w.settleGroup(ctx, accountID, r.groupKey)
		if err != nil {
			return nil, err
		}
		groups[r.groupKey] = outcome{primary: primary, live: int64(live)}
	}
	evs := make([]events.Event, 0, len(rows))
	for _, r := range rows {
		f, ok := folders[r.folderID]
		if !ok {
			var err error
			if f, err = folderOn(ctx, w.tx, accountID, r.folderID); err != nil {
				return nil, err
			}
			folders[r.folderID] = f
		}
		g := groups[r.groupKey]
		var (
			ev  events.Event
			err error
		)
		if g.live > 0 || s.moves.maybeGone(r.folderID, r.uidvalidity, r.uid, s.now()) {
			ev, err = events.New(events.TypeMessageMoved, accountID, now, MessageMoved{
				AccountID: accountID, MessageID: r.id, FolderID: r.folderID, FolderRole: string(f.Role),
				NewCopy: false, To: nil, PrimaryID: g.primary,
			})
		} else {
			ev, err = events.New(events.TypeMessageDeleted, accountID, now, MessageDeleted{
				AccountID: accountID, MessageID: r.id, FolderID: r.folderID, FolderRole: string(f.Role),
			})
		}
		if err != nil {
			return nil, err
		}
		evs = append(evs, ev)
	}
	return evs, nil
}

// ReclaimCandidate is an indexed row that may be a summary's message under an
// older UID: same folder, same UIDVALIDITY, same Message-ID, INTERNALDATE and
// size, another UID.
type ReclaimCandidate struct {
	UID    imap.UID // the summary's UID
	RowID  int64
	OldUID imap.UID
	// Vanished rows were already found missing by an expunge diff, so the
	// old UID is known to be gone; the others need confirming.
	Vanished bool
}

// ReclaimCandidates finds, for summaries the index does not hold under their
// UID, rows that may be the same message under the UID it had before the
// server reassigned it (Exchange does this after moving a mailbox).
//
// A candidate is not proof: a genuine duplicate looks the same. The caller
// confirms by fetching the old UID — an empty answer means it is gone and the
// row can follow its message — and passes the confirmed ones to
// ApplySummaries as Reclaim. Messages without a Message-ID are never
// candidates. Any number of rows may look like one message, and RowsAtOnce of
// them are returned at most: a message found by none of those is indexed again,
// under another id.
func (s *Store) ReclaimCandidates(ctx context.Context, folderID int64, uidvalidity uint32, sums []provider.Summary) ([]ReclaimCandidate, error) {
	var out []ReclaimCandidate
	for _, sum := range sums {
		if sum.UID == 0 {
			continue
		}
		m := normalize(sum, s.now())
		if m.messageID == "" {
			continue
		}
		var one int
		err := s.r.QueryRowContext(ctx, `SELECT 1 FROM messages WHERE folder_id = ? AND uidvalidity = ? AND uid = ?`,
			folderID, uidvalidity, uint32(m.uid)).Scan(&one)
		if err == nil {
			continue
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("store: find reclaim candidates: %w", err)
		}
		rows, err := loadRows(ctx, s.r, reclaimSQL,
			folderID, uidvalidity, m.messageID, m.internalDate, m.size, uint32(m.uid), RowsAtOnce)
		if err != nil {
			return nil, err
		}
		for _, r := range rows {
			out = append(out, ReclaimCandidate{UID: m.uid, RowID: r.id, OldUID: r.uid, Vanished: r.vanishedAt != 0})
		}
	}
	return out, nil
}

// FlagBatch is a FETCH (UID FLAGS [MODSEQ]) answer for one folder, or some of
// one. An answer may be about every message of a folder, so whoever writes a long
// one compares it first (CompareFlags), and writes what is left of it a few
// messages at a time: a batch is one transaction, and everybody else's writes
// wait for it.
type FlagBatch struct {
	AccountID   string
	FolderID    int64
	UIDValidity uint32
	Updates     []provider.FlagUpdate
	// HighestModSeq, when non-zero, is recorded as the folder's CONDSTORE
	// position in the same transaction. Pass it only once the fetch it came
	// with has completed without error.
	HighestModSeq uint64
	// ActionMark is what Store.ActionMark said before the flags were
	// fetched, as for SummaryBatch: an answer read before an action set a
	// row's flags leaves them alone. Zero is older than any action.
	ActionMark uint64
	Now        time.Time
}

// FlagResult is what a flag batch did.
type FlagResult struct {
	Changed int
	// Unknown are UIDs the server reported that the index does not hold:
	// new messages, for the caller to fetch as summaries.
	Unknown []imap.UID
	Events  []events.Event
}

// CompareFlags reads what of a batch the index does not hold, with nobody
// waiting for it: the updates that say something a row does not, one for each
// message, and the UIDs there is no row for. Most of what a server lists is
// neither, and ApplyFlags judges the rest again as it writes it.
func (s *Store) CompareFlags(ctx context.Context, b FlagBatch) (differ []provider.FlagUpdate, unknown []imap.UID, err error) {
	uids := make([]imap.UID, 0, len(b.Updates))
	for _, u := range b.Updates {
		uids = append(uids, u.UID)
	}
	held, err := loadRows(ctx, s.r, rowsOfUIDsSQL, b.FolderID, b.UIDValidity, uidList(uids))
	if err != nil {
		return nil, nil, err
	}
	rows := make(map[imap.UID]*row, len(held))
	for i := range held {
		rows[held[i].uid] = &held[i]
	}
	at := make(map[imap.UID]int, len(b.Updates))
	for _, u := range b.Updates {
		if u.UID == 0 || s.moves.isGone(b.FolderID, b.UIDValidity, u.UID, s.now()) {
			continue // as ApplyFlags does
		}
		r := rows[u.UID]
		if r == nil {
			unknown = append(unknown, u.UID)
			continue
		}
		m := meta{flags: NormalizeFlags(u.Flags), modseq: clampInt64(u.ModSeq)}
		if staleModSeq(m.modseq, r.modseq) || !saysMore(*r, m) {
			continue
		}
		// What a server says of one message twice is written once, as it said
		// it last.
		if i, twice := at[u.UID]; twice {
			differ[i] = u
		} else {
			at[u.UID] = len(differ)
			differ = append(differ, u)
		}
		r.flags, r.vanishedAt = m.flags, 0
		if m.modseq != 0 {
			r.modseq = m.modseq
		}
	}
	return differ, unknown, nil
}

// saysMore reports whether an answer about a row says anything the row does not
// hold.
func saysMore(r row, m meta) bool {
	return !equalStrings(r.flags, m.flags) || r.vanishedAt != 0 || (m.modseq != 0 && m.modseq != r.modseq)
}

// rowsOfUIDsSQL reads the rows of one folder that a list of UIDs names.
const rowsOfUIDsSQL = `SELECT ` + rowColumns + ` FROM messages
	WHERE folder_id = ? AND uidvalidity = ? AND uid IN (SELECT value FROM json_each(?))`

// uidList is uids as json_each reads them.
func uidList(uids []imap.UID) string {
	list := make([]byte, 0, 2+8*len(uids))
	for _, uid := range uids {
		list = append(strconv.AppendUint(list, uint64(uid), 10), ',')
	}
	return "[" + strings.TrimSuffix(string(list), ",") + "]"
}

// ApplyFlags writes flag updates, announcing each row whose flags changed.
// A UID the server reports is a UID that exists, so a tombstone on it is
// lifted.
func (s *Store) ApplyFlags(ctx context.Context, tx *sql.Tx, b FlagBatch) (FlagResult, error) {
	if err := s.RequireSyncEligibleTx(ctx, tx, b.AccountID); err != nil {
		return FlagResult{}, err
	}
	folder, err := indexFolder(ctx, tx, b.AccountID, b.FolderID, b.UIDValidity)
	if err != nil {
		return FlagResult{}, err
	}
	now := b.Now
	if now.IsZero() {
		now = s.now()
	}
	var (
		res    FlagResult
		evs    []events.Event
		settle = map[string]bool{}
		rows   = newRowWriter(tx)
	)
	defer rows.close()
	for _, u := range b.Updates {
		if u.UID == 0 || s.moves.isGone(folder.ID, b.UIDValidity, u.UID, s.now()) {
			// A UID a person moved away since this was read: known, and gone.
			continue
		}
		r, found, err := rows.load(ctx, rowOfUIDSQL, folder.ID, b.UIDValidity, uint32(u.UID))
		if err != nil {
			return FlagResult{}, err
		}
		if !found {
			res.Unknown = append(res.Unknown, u.UID)
			continue
		}
		m := meta{flags: NormalizeFlags(u.Flags), modseq: clampInt64(u.ModSeq)}
		if staleModSeq(m.modseq, r.modseq) || s.moves.flagsNewer(r.id, b.ActionMark, m.modseq, s.now()) {
			// Read before a person's action set these flags.
			continue
		}
		if !saysMore(r, m) {
			continue
		}
		changed := !equalStrings(r.flags, m.flags)
		if _, err := rows.refreshRow(ctx, r, m, now, nil); err != nil {
			return FlagResult{}, err
		}
		if r.vanishedAt != 0 {
			settle[r.groupKey] = true
		}
		if changed {
			res.Changed++
			ev, err := events.New(events.TypeMessageFlags, b.AccountID, now, flagsPayload(b.AccountID, r.id, folder.ID, m.flags))
			if err != nil {
				return FlagResult{}, err
			}
			evs = append(evs, ev)
		}
	}
	for key := range settle {
		if _, _, err := rows.settleGroup(ctx, b.AccountID, key); err != nil {
			return FlagResult{}, err
		}
	}
	if b.HighestModSeq != 0 {
		if err := UpdateFolderSync(ctx, tx, folder.ID, FolderSync{HighestModSeq: &b.HighestModSeq}); err != nil {
			return FlagResult{}, err
		}
	}
	if res.Events, err = journal(ctx, s, tx, evs); err != nil {
		return FlagResult{}, err
	}
	return res, nil
}

// staleModSeq reports whether an answer's modification sequence is older than
// the one the row already has: with CONDSTORE a message's MODSEQ only grows,
// so the answer was read before a change the index has recorded — a flag a
// person just set, echoed by the server with its new sequence. Applying it
// would put the old flags back until the next pass.
func staleModSeq(answer, stored int64) bool {
	return answer != 0 && stored != 0 && answer < stored
}

func flagsPayload(accountID string, id, folderID int64, flags []string) MessageFlags {
	bits := bitsOf(flags)
	if flags == nil {
		flags = []string{}
	}
	return MessageFlags{
		AccountID: accountID, MessageID: id, FolderID: folderID, Flags: flags,
		Seen: bits.seen == 1, Flagged: bits.flagged == 1, Answered: bits.answered == 1,
		Draft: bits.draft == 1, Deleted: bits.deleted == 1,
	}
}

// UIDDiff is one UID SEARCH of a folder, to compare with the index.
type UIDDiff struct {
	FolderID    int64
	UIDValidity uint32
	// Floor is the folder's backfill floor: rows and server UIDs below it
	// are outside the window the index holds.
	Floor imap.UID
	// Upto, when non-zero, leaves rows above it alone: they were indexed
	// after the search was taken and cannot be judged by it.
	Upto imap.UID
	// ServerUIDs is what the search returned, in ascending order, each once.
	ServerUIDs []imap.UID
}

// UIDDifference is where the index and a search of the server disagree.
type UIDDifference struct {
	// Missing are UIDs the server has above the floor that the index holds
	// in no form. Those above the folder's max_seen_uid arrived after sync
	// started: fetch them as new mail. The others are gaps — mostly a
	// message whose INTERNALDATE fell outside the initial window — to fetch
	// quietly, and only if they are inside the window after all.
	Missing []imap.UID
	// Absent are the UIDs of rows the server lists no more, and Back the ones
	// of rows a diff missed before and the server lists again.
	Absent, Back []imap.UID
}

// CompareUIDs compares the server's UIDs with the index, both ways, and writes
// nothing: a folder of any size is compared with nobody waiting for it, and what
// differs is written after, a few rows at a time (ApplyUIDDiff).
func (s *Store) CompareUIDs(ctx context.Context, d UIDDiff) (UIDDifference, error) {
	rs, err := s.r.QueryContext(ctx, `SELECT uid, vanished_at FROM messages
		WHERE folder_id = ? AND uidvalidity = ? AND uid >= ? AND stale = 0 ORDER BY uid`,
		d.FolderID, d.UIDValidity, uint32(d.Floor))
	if err != nil {
		return UIDDifference{}, fmt.Errorf("store: compare uids: %w", err)
	}
	//nolint:errcheck // read to the end below
	defer func() { _ = rs.Close() }()
	var out UIDDifference
	left := d.ServerUIDs // the ones no row has been compared with yet
	// upto takes the server's UIDs below uid, which no row holds, and reports
	// whether uid comes next.
	upto := func(uid imap.UID) bool {
		for len(left) > 0 && left[0] < uid {
			if left[0] >= d.Floor && left[0] != 0 {
				out.Missing = append(out.Missing, left[0])
			}
			left = left[1:]
		}
		return len(left) > 0 && left[0] == uid
	}
	for rs.Next() {
		var (
			uid      uint32
			vanished int64
		)
		if err := rs.Scan(&uid, &vanished); err != nil {
			return UIDDifference{}, fmt.Errorf("store: compare uids: %w", err)
		}
		present := upto(imap.UID(uid))
		if present {
			left = left[1:]
		}
		switch {
		case d.Upto != 0 && imap.UID(uid) > d.Upto:
			// Not examined, but held: a server UID among them is not missing.
		case present && vanished != 0:
			out.Back = append(out.Back, imap.UID(uid))
		case !present:
			out.Absent = append(out.Absent, imap.UID(uid))
		}
	}
	if err := rs.Err(); err != nil {
		return UIDDifference{}, fmt.Errorf("store: compare uids: %w", err)
	}
	upto(math.MaxUint32)
	if len(left) > 0 {
		out.Missing = append(out.Missing, left[0]) // the highest UID there can be
	}
	return out, nil
}

// UIDChange is what a comparison found of some rows of a folder, to write.
type UIDChange struct {
	AccountID   string
	FolderID    int64
	UIDValidity uint32
	// Absent and Back are UIDDifference's, or some of them: a change is one
	// transaction, and everybody else's writes wait for it.
	Absent, Back []imap.UID
	// Compared is that this is the last of a comparison, which is recorded as
	// the folder's.
	Compared bool
	Now      time.Time
}

// DiffResult is what a change did.
type DiffResult struct {
	Tombstoned int // absent for the first time: hidden, kept
	Deleted    int // absent for the second consecutive time: gone
	Revived    int // absent last time, present now
	Events     []events.Event
}

// ApplyUIDDiff writes what a comparison found (CompareUIDs), judging each row as
// it is by now.
//
// A row the server no longer lists is tombstoned the first time (vanished_at:
// hidden from listings, kept) and deleted only when the next diff finds it
// absent again. A search that failed halfway, or a UID the server reassigned,
// therefore never destroys a row on one reading, and no comparison may name a
// row twice. A tombstoned row the server lists again is revived: absences must
// be consecutive. Deleting announces message.deleted, or a copy removed when
// another folder still holds the message; nothing is announced for a tombstone.
func (s *Store) ApplyUIDDiff(ctx context.Context, tx *sql.Tx, c UIDChange) (DiffResult, error) {
	if err := s.RequireSyncEligibleTx(ctx, tx, c.AccountID); err != nil {
		return DiffResult{}, err
	}
	folder, err := indexFolder(ctx, tx, c.AccountID, c.FolderID, c.UIDValidity)
	if err != nil {
		return DiffResult{}, err
	}
	now := c.Now
	if now.IsZero() {
		now = s.now()
	}
	var (
		res    DiffResult
		gone   []row
		settle = map[string]bool{}
		rows   = newRowWriter(tx)
	)
	defer rows.close()
	for _, side := range []struct {
		uids    []imap.UID
		present bool
	}{{c.Absent, false}, {c.Back, true}} {
		if len(side.uids) == 0 {
			continue
		}
		named, err := loadRows(ctx, tx, rowsOfUIDsSQL+` AND stale = 0 ORDER BY uid`, folder.ID, c.UIDValidity, uidList(side.uids))
		if err != nil {
			return DiffResult{}, err
		}
		for _, r := range named {
			switch {
			case side.present && r.vanishedAt != 0:
				if _, err := rows.exec(ctx, reviveRowSQL, now.Unix(), r.id); err != nil {
					return DiffResult{}, fmt.Errorf("store: revive message: %w", err)
				}
				settle[r.groupKey] = true
				res.Revived++
			case side.present:
			case r.vanishedAt == 0:
				if _, err := rows.exec(ctx, tombstoneRowSQL, now.Unix(), now.Unix(), r.id); err != nil {
					return DiffResult{}, fmt.Errorf("store: tombstone message: %w", err)
				}
				settle[r.groupKey] = true
				res.Tombstoned++
			default:
				gone = append(gone, r)
			}
		}
	}

	evs, err := s.deleteRowsTx(ctx, rows, c.AccountID, gone, map[int64]Folder{folder.ID: folder}, now)
	if err != nil {
		return DiffResult{}, err
	}
	res.Deleted = len(gone)
	for _, r := range gone {
		delete(settle, r.groupKey) // deleteRowsTx settled it
	}
	for key := range settle {
		if _, _, err := rows.settleGroup(ctx, c.AccountID, key); err != nil {
			return DiffResult{}, err
		}
	}
	if c.Compared {
		if err := UpdateFolderSync(ctx, tx, folder.ID, FolderSync{LastFullUIDScanAt: &now}); err != nil {
			return DiffResult{}, err
		}
	}
	if res.Events, err = journal(ctx, s, tx, evs); err != nil {
		return DiffResult{}, err
	}
	return res, nil
}

// ResyncStart is where a resync begins.
type ResyncStart struct {
	// Oldest is the oldest INTERNALDATE the folder's rows have, zero when there
	// are none. Search from there, not from the initial window, or everything
	// older than the window would be deleted at the end. A resync resumed after
	// an interruption counts the rows the first attempt found again too: what
	// the folder is compared with from then on begins with them.
	Oldest time.Time
	// From is what the folder was when this resync first began:
	// ResyncFromLive or ResyncFromInitial. A resync resumed after an
	// interruption keeps what the first attempt recorded.
	From string
	// Left is that not every row is marked yet: ContinueResync marks the next
	// ones. Until it is false the folder keeps the UIDVALIDITY it had.
	Left bool

	accountID   string
	folderID    int64
	uidvalidity uint32
	// after is the last row looked at, in the order they are taken in.
	after struct{ uidvalidity, uid uint32 }
}

// BeginResync starts resynchronising a folder whose UIDVALIDITY changed,
// without deleting anything: every row is marked stale and keeps its id, the
// folder takes the new UIDVALIDITY with its UID marks cleared, and ApplyResync
// batches then claim stale rows by content.
//
// It marks RowsAtOnce rows at most, and ContinueResync the next ones, each in a
// transaction of its own, while the start they return says that any are left. The
// folder takes the new UIDVALIDITY with the last of them: a row not marked yet has
// a UID of the old one, and whoever acts on it selects the folder under the
// UIDVALIDITY recorded here, which the server then refuses. Under the new one that
// UID would be another message. A resync cut short between two of them is begun
// again, by the state it left the folder in or by its stale rows.
//
// from is what the folder is now, ResyncFromLive or ResyncFromInitial. It is
// recorded only when no resync is in progress: resuming one that a dropped
// connection or a failure interrupted — by then the folder says "resync" or
// "error", not what it was — keeps what the first attempt recorded, so it
// ends the same way.
func (s *Store) BeginResync(ctx context.Context, tx *sql.Tx, accountID string, folderID int64, st provider.FolderStatus, from string) (ResyncStart, error) {
	if err := s.RequireSyncEligibleTx(ctx, tx, accountID); err != nil {
		return ResyncStart{}, err
	}
	folder, err := folderOn(ctx, tx, accountID, folderID)
	if err != nil {
		return ResyncStart{}, err
	}
	if folder.ResyncFrom != "" {
		from = folder.ResyncFrom
	}
	if from != ResyncFromInitial {
		from = ResyncFromLive
	}
	_, err = tx.ExecContext(ctx, `UPDATE folders SET uidnext = ?, highest_modseq = ?, server_count = ?,
		max_seen_uid = 0, backfill_floor = 0, backfill_cursor = 0, sync_state = 'resync', resync_from = ? WHERE id = ?`,
		uint32(st.UIDNext), clampInt64(st.HighestModSeq), st.NumMessages, from, folderID)
	if err != nil {
		return ResyncStart{}, fmt.Errorf("store: begin resync: %w", err)
	}
	return markStale(ctx, tx, ResyncStart{From: from, accountID: accountID, folderID: folderID, uidvalidity: st.UIDValidity})
}

// ContinueResync marks the next rows of a folder whose resync began with more of
// them than one transaction takes (ResyncStart.Left).
func (s *Store) ContinueResync(ctx context.Context, tx *sql.Tx, start ResyncStart) (ResyncStart, error) {
	if err := s.RequireSyncEligibleTx(ctx, tx, start.accountID); err != nil {
		return ResyncStart{}, err
	}
	if _, err := folderOn(ctx, tx, start.accountID, start.folderID); err != nil {
		return ResyncStart{}, err
	}
	return markStale(ctx, tx, start)
}

// markStale looks at the next RowsAtOnce rows of a resyncing folder, marks the
// ones from before the change stale, and with the last of them gives the folder
// its new UIDVALIDITY.
//
// The primary of a group that becomes stale so is handed, in the same
// transaction, to a copy elsewhere that is live and not stale: a Gmail message in
// the INBOX and All Mail must stay in the listing of everything, as its All Mail
// copy, while the INBOX is read again. A claim settles the group once more, and
// the row the resync finds becomes the primary again.
func markStale(ctx context.Context, tx *sql.Tx, start ResyncStart) (ResyncStart, error) {
	ids, err := start.next(ctx, tx)
	if err != nil {
		return ResyncStart{}, err
	}
	if len(ids) > 0 {
		list, err := json.Marshal(ids)
		if err != nil {
			return ResyncStart{}, fmt.Errorf("store: mark rows stale: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE messages SET stale = 1 WHERE id IN (SELECT value FROM json_each(?))`,
			string(list)); err != nil {
			return ResyncStart{}, fmt.Errorf("store: mark rows stale: %w", err)
		}
		keys, err := stalePrimaryGroups(ctx, tx, string(list))
		if err != nil {
			return ResyncStart{}, err
		}
		rows := newRowWriter(tx)
		defer rows.close()
		for _, key := range keys {
			if _, _, err := rows.settleGroup(ctx, start.accountID, key); err != nil {
				return ResyncStart{}, err
			}
		}
	}
	if !start.Left {
		if _, err := tx.ExecContext(ctx, `UPDATE folders SET uidvalidity = ? WHERE id = ?`,
			start.uidvalidity, start.folderID); err != nil {
			return ResyncStart{}, fmt.Errorf("store: begin resync: %w", err)
		}
	}
	return start, nil
}

// next looks at the next rows of the folder, and returns the ones to mark.
func (r *ResyncStart) next(ctx context.Context, tx *sql.Tx) ([]int64, error) {
	rs, err := tx.QueryContext(ctx, `SELECT id, uidvalidity, uid, internal_date, stale FROM messages
		WHERE folder_id = ? AND (uidvalidity, uid) > (?, ?) ORDER BY uidvalidity, uid LIMIT ?`,
		r.folderID, r.after.uidvalidity, r.after.uid, RowsAtOnce)
	if err != nil {
		return nil, fmt.Errorf("store: find rows to mark stale: %w", err)
	}
	//nolint:errcheck // read to the end below
	defer func() { _ = rs.Close() }()
	var (
		ids    []int64
		looked int
	)
	for rs.Next() {
		var (
			id, date int64
			stale    bool
		)
		if err := rs.Scan(&id, &r.after.uidvalidity, &r.after.uid, &date, &stale); err != nil {
			return nil, fmt.Errorf("store: find rows to mark stale: %w", err)
		}
		looked++
		if r.after.uidvalidity != r.uidvalidity && !stale {
			ids = append(ids, id)
		}
		if at := time.Unix(date, 0).UTC(); r.Oldest.IsZero() || at.Before(r.Oldest) {
			r.Oldest = at
		}
	}
	if err := rs.Err(); err != nil {
		return nil, fmt.Errorf("store: find rows to mark stale: %w", err)
	}
	r.Left = looked == RowsAtOnce
	return ids, nil
}

// stalePrimaryGroups lists the groups whose primary is one of these rows, which
// are stale, while another copy is live and not stale. ids is a JSON list.
func stalePrimaryGroups(ctx context.Context, tx *sql.Tx, ids string) ([]string, error) {
	rs, err := tx.QueryContext(ctx, `SELECT DISTINCT m.group_key FROM messages m
		WHERE m.id IN (SELECT value FROM json_each(?)) AND m.dup_of IS NULL
		  AND EXISTS (SELECT 1 FROM messages o WHERE o.account_id = m.account_id AND o.group_key = m.group_key
		              AND o.id <> m.id AND o.stale = 0 AND o.vanished_at = 0)`, ids)
	if err != nil {
		return nil, fmt.Errorf("store: find stale primaries: %w", err)
	}
	//nolint:errcheck // read to the end below
	defer func() { _ = rs.Close() }()
	var keys []string
	for rs.Next() {
		var key string
		if err := rs.Scan(&key); err != nil {
			return nil, fmt.Errorf("store: find stale primaries: %w", err)
		}
		keys = append(keys, key)
	}
	if err := rs.Err(); err != nil {
		return nil, fmt.Errorf("store: find stale primaries: %w", err)
	}
	return keys, nil
}

// FinishResync ends a resync: the rows no new UID claimed are deleted — those
// are real deletions, and are announced as such — the folder goes live, and
// one folder.changed closes it: resync_done, or initial_done when the resync
// began before the folder's initial sync had finished (BeginResync recorded
// it), because this resync is what finished it. A consumer waiting for a
// folder's initial_done must get one.
//
// It deletes RowsAtOnce rows at most, and reports whether any are left: it is
// asked again then, in another transaction, and the resync goes on until the
// last of them go, in the one that ends it. So a resync cut short meanwhile
// always has some to be found by (HasStaleRows).
func (s *Store) FinishResync(ctx context.Context, tx *sql.Tx, accountID string, folderID int64, now time.Time) (evs []events.Event, left bool, err error) {
	if err := s.RequireSyncEligibleTx(ctx, tx, accountID); err != nil {
		return nil, false, err
	}
	folder, err := folderOn(ctx, tx, accountID, folderID)
	if err != nil {
		return nil, false, err
	}
	if now.IsZero() {
		now = s.now()
	}
	stale, err := loadRows(ctx, tx, `SELECT `+rowColumns+` FROM messages WHERE folder_id = ? AND stale = 1 LIMIT ?`,
		folderID, RowsAtOnce+1)
	if err != nil {
		return nil, false, err
	}
	if left = len(stale) > RowsAtOnce; left {
		stale = stale[:RowsAtOnce]
	}
	rows := newRowWriter(tx)
	defer rows.close()
	evs, err = s.deleteRowsTx(ctx, rows, accountID, stale, map[int64]Folder{folder.ID: folder}, now)
	if err != nil {
		return nil, false, err
	}
	if left {
		evs, err = journal(ctx, s, tx, evs)
		return evs, left, err
	}
	live, none := FolderStateLive, ""
	if err := UpdateFolderSync(ctx, tx, folderID, FolderSync{SyncState: &live, LastSyncedAt: &now, ResyncFrom: &none}); err != nil {
		return nil, false, err
	}
	change := FolderResyncDone
	if folder.ResyncFrom == ResyncFromInitial {
		change = FolderInitialDone
		if err := completeInitialCount(ctx, tx, folderID); err != nil {
			return nil, false, err
		}
	}
	var count int
	if err := tx.QueryRowContext(ctx, `SELECT local_count FROM folders WHERE id = ?`, folderID).Scan(&count); err != nil {
		return nil, false, fmt.Errorf("store: finish resync: %w", err)
	}
	ev, err := events.New(events.TypeFolderChanged, accountID, now, FolderChanged{
		AccountID: accountID, FolderID: folder.ID, Name: folder.Name, Role: string(folder.Role),
		Change: change, Count: count,
	})
	if err != nil {
		return nil, false, err
	}
	evs, err = journal(ctx, s, tx, append(evs, ev))
	return evs, false, err
}

// HasStaleRows reports whether a folder still holds rows a UIDVALIDITY
// resync has not yet claimed or deleted: a resync that was interrupted, and
// must be finished before the folder is treated as live again.
func (s *Store) HasStaleRows(ctx context.Context, folderID int64) (bool, error) {
	var one int
	err := s.r.QueryRowContext(ctx, `SELECT 1 FROM messages WHERE folder_id = ? AND stale = 1 LIMIT 1`, folderID).Scan(&one)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("store: look for stale rows: %w", err)
	}
	return true, nil
}

// LocalUIDs lists the UIDs the index holds for a folder under a UIDVALIDITY,
// between lo and hi inclusive (hi zero: no upper bound), ascending. Stale rows
// are never included; tombstoned ones only when asked.
func (s *Store) LocalUIDs(ctx context.Context, folderID int64, uidvalidity uint32, lo, hi imap.UID, includeVanished bool) ([]imap.UID, error) {
	upper := uint32(hi)
	if upper == 0 {
		upper = ^uint32(0)
	}
	query := `SELECT uid FROM messages WHERE folder_id = ? AND uidvalidity = ? AND uid >= ? AND uid <= ? AND stale = 0`
	if !includeVanished {
		query += ` AND vanished_at = 0`
	}
	rs, err := s.r.QueryContext(ctx, query+` ORDER BY uid`, folderID, uidvalidity, uint32(lo), upper)
	if err != nil {
		return nil, fmt.Errorf("store: list indexed uids: %w", err)
	}
	//nolint:errcheck // read to the end below
	defer func() { _ = rs.Close() }()
	var out []imap.UID
	for rs.Next() {
		var uid uint32
		if err := rs.Scan(&uid); err != nil {
			return nil, fmt.Errorf("store: list indexed uids: %w", err)
		}
		out = append(out, imap.UID(uid))
	}
	if err := rs.Err(); err != nil {
		return nil, fmt.Errorf("store: list indexed uids: %w", err)
	}
	return out, nil
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func mustJSON(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		// Only strings and plain structs reach here; a failure would be a
		// programming error, and an empty list is the honest fallback.
		return "[]"
	}
	if string(b) == "null" {
		return "[]"
	}
	return string(b)
}

func clampInt64(v uint64) int64 {
	if v > 1<<63-1 {
		return 1<<63 - 1
	}
	return int64(v)
}
