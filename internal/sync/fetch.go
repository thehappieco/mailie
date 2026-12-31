package sync

import (
	"context"
	"database/sql"
	"slices"
	"sort"
	"time"

	"github.com/emersion/go-imap/v2"

	"github.com/thehappieco/mailie/internal/events"
	"github.com/thehappieco/mailie/internal/provider"
	"github.com/thehappieco/mailie/internal/store"
)

// startInitial opens a folder's initial sync: it searches the window, and
// records where the folder stands — where the window starts, fixed from now
// on, UIDVALIDITY, the modification sequence to ask CHANGEDSINCE from, the
// lowest UID the window wants (the floor the expunge diff never looks
// below), the resume cursor, and the highest UID already on the server,
// which is where "new mail" starts.
//
// That mark is UIDNEXT-1, not the highest UID in the window: a message
// appended with an old date sits above the window's last UID, and counting
// from the window would announce it as new mail on the next pass.
func (p *pass) startInitial(ctx context.Context, f store.Folder, sel provider.FolderStatus) (store.Folder, error) {
	window := p.newWindow()
	uids, err := p.s.UIDs(ctx, uidRange(1, 0), window)
	if err != nil {
		return f, err
	}
	uids = sortedUnique(uids)
	floor := sel.UIDNext
	if floor == 0 {
		floor = 1
	}
	var maxSeen imap.UID
	if sel.UIDNext > 0 {
		maxSeen = sel.UIDNext - 1
	}
	var cursor imap.UID
	if n := len(uids); n > 0 {
		floor = uids[0]
		maxSeen = max(maxSeen, uids[n-1])
		cursor = uids[n-1] + 1 // nothing fetched yet
	}
	initial := store.FolderStateInitial
	total, fetched := len(uids), 0
	empty := ""
	now := p.now()
	err = p.m.commit(ctx, p.acct.ID, func(tx *sql.Tx) ([]events.Event, error) {
		err := store.UpdateFolderSync(ctx, tx, f.ID, store.FolderSync{
			UIDValidity: &sel.UIDValidity, UIDNext: &sel.UIDNext, HighestModSeq: &sel.HighestModSeq,
			MaxSeenUID: &maxSeen, BackfillFloor: &floor, BackfillCursor: &cursor, ServerCount: &sel.NumMessages,
			SyncState: &initial, SyncError: &empty, InitialTotal: &total, InitialFetched: &fetched,
			InitialSince: &window,
		})
		if err != nil || len(uids) > 0 {
			return nil, err
		}
		// Nothing in the window: the folder is live at once.
		return p.m.store.FinishInitial(ctx, tx, p.acct.ID, f.ID, now)
	})
	if err != nil {
		return f, err
	}
	if len(uids) == 0 {
		p.progress(ctx, true)
	}
	return p.m.store.Folder(ctx, p.acct.ID, f.ID)
}

// backfill fetches up to Options.BackfillSlice batches of the initial window,
// newest first, each in its own transaction that also moves the resume
// cursor, and announces none of it: this is mail the person already has.
// Once the window is exhausted the folder goes live with one
// folder.changed{initial_done}. It reports whether the window is done.
//
// How many messages go together is found once and kept in st: a folder of heavy
// ones takes hundreds of slices, and each would begin by having two hundred of
// them described to keep the first few.
func (p *pass) backfill(ctx context.Context, f store.Folder, st *folderSched) (bool, error) {
	o := p.m.opts
	now := p.now()
	remaining := []imap.UID{}
	if f.BackfillCursor > f.BackfillFloor && f.BackfillCursor > 1 {
		found, err := p.s.UIDs(ctx, uidRange(f.BackfillFloor, f.BackfillCursor-1), p.windowOf(f))
		if err != nil {
			return false, err
		}
		remaining = within(sortedUnique(found), f.BackfillFloor, f.BackfillCursor-1)
	}
	at := p.placeOf(f)
	// Newest first.
	sort.Slice(remaining, func(i, j int) bool { return remaining[i] > remaining[j] })
	if st.batch == 0 {
		st.batch = o.BatchSize
	}
	for b := 0; b < o.BackfillSlice && len(remaining) > 0; b++ {
		n := p.m.unreadable.batch(at, st.batch, len(remaining), func(i int) imap.UID { return remaining[i] })
		got, err := p.fetch(ctx, at, remaining[:n])
		if err != nil {
			return false, err
		}
		st.batch = o.nextSize(st.batch, n, got.done)
		lowest := remaining[got.done-1]
		remaining = remaining[got.done:]
		err = p.m.commit(ctx, p.acct.ID, func(tx *sql.Tx) ([]events.Event, error) {
			res, err := p.m.store.ApplySummaries(ctx, tx, store.SummaryBatch{
				AccountID: p.acct.ID, FolderID: f.ID, UIDValidity: f.UIDValidity, Mode: store.ApplyQuiet,
				Summaries: got.sums, BackfillCursor: &lowest, ActionMark: got.mark, Now: now,
			})
			return res.Events, err
		})
		if err != nil {
			return false, err
		}
		p.progress(ctx, false)
	}
	if len(remaining) > 0 {
		return false, nil
	}
	err := p.m.commit(ctx, p.acct.ID, func(tx *sql.Tx) ([]events.Event, error) {
		return p.m.store.FinishInitial(ctx, tx, p.acct.ID, f.ID, now)
	})
	if err != nil {
		return false, err
	}
	p.m.log.Info("folder initial sync finished", "account", p.acct.ID, "folder", f.ID, "role", string(f.Role))
	p.progress(ctx, true)
	return true, nil
}

// fetchNew fetches what arrived above the folder's high-water mark, oldest
// first, and announces it. It reports how many UIDs arrived.
//
// The search is skipped when UIDNEXT has not moved and the count is what it
// was — unless something signalled the folder: an IDLE EXISTS may come
// before UIDNEXT is updated on some servers.
func (p *pass) fetchNew(ctx context.Context, f store.Folder, sel provider.FolderStatus, forced bool) (int, error) {
	mark := f.MaxSeenUID
	if !forced && sel.UIDNext != 0 && sel.UIDNext <= mark+1 && sel.NumMessages == f.ServerCount {
		return 0, nil
	}
	found, err := p.s.UIDs(ctx, uidRange(mark+1, 0), time.Time{})
	if err != nil {
		return 0, err
	}
	// A message that is left out may be the newest there is, found by every
	// search above the mark until one comes after it: it did not arrive.
	arrived := p.m.unreadable.readable(p.placeOf(f), within(sortedUnique(found), mark+1, 0))
	if len(arrived) == 0 {
		return 0, nil
	}
	return len(arrived), p.fetchAndApply(ctx, f, arrived, store.ApplyLive)
}

// fetchAndApply fetches summaries for UIDs the index lacks, in batches
// oldest first, and writes each batch in its own transaction. A live batch
// first looks for rows the server moved to a new UID (Exchange reassigns
// them), so a message it already knows is not announced as new.
func (p *pass) fetchAndApply(ctx context.Context, f store.Folder, uids []imap.UID, mode store.ApplyMode) error {
	at := p.placeOf(f)
	uids = sortedUnique(uids)
	size := p.m.opts.BatchSize
	for len(uids) > 0 {
		n := p.m.unreadable.batch(at, size, len(uids), func(i int) imap.UID { return uids[i] })
		got, err := p.fetch(ctx, at, uids[:n])
		if err != nil {
			return err
		}
		size = p.m.opts.nextSize(size, n, got.done)
		uids = uids[got.done:]
		if len(got.sums) == 0 {
			continue
		}
		var reclaim map[imap.UID]int64
		if mode == store.ApplyLive {
			if reclaim, err = p.reclaims(ctx, f, got.sums); err != nil {
				return err
			}
		}
		now := p.now()
		err = p.m.commit(ctx, p.acct.ID, func(tx *sql.Tx) ([]events.Event, error) {
			res, err := p.m.store.ApplySummaries(ctx, tx, store.SummaryBatch{
				AccountID: p.acct.ID, FolderID: f.ID, UIDValidity: f.UIDValidity, Mode: mode,
				Summaries: got.sums, Reclaim: reclaim, ActionMark: got.mark, Now: now,
			})
			return res.Events, err
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// reclaims confirms which summaries are messages the index holds under an
// older UID in the same folder. A candidate is only a candidate — a genuine
// duplicate looks the same — so the old UID is fetched: an empty answer
// means it is gone and the row follows its message. A row an expunge diff
// already found missing needs no asking.
func (p *pass) reclaims(ctx context.Context, f store.Folder, sums []provider.Summary) (map[imap.UID]int64, error) {
	cands, err := p.m.store.ReclaimCandidates(ctx, f.ID, f.UIDValidity, sums)
	if err != nil || len(cands) == 0 {
		return nil, err
	}
	out := map[imap.UID]int64{}
	taken := map[int64]bool{}
	for _, c := range cands {
		if _, done := out[c.UID]; done || taken[c.RowID] {
			continue
		}
		gone := c.Vanished
		if !gone {
			ups, err := p.s.FetchFlags(ctx, imap.UIDSetNum(c.OldUID), 0)
			if err != nil {
				return nil, err
			}
			gone = true
			for _, u := range ups {
				if u.UID == c.OldUID {
					gone = false
				}
			}
		}
		if gone {
			out[c.UID] = c.RowID
			taken[c.RowID] = true
		}
	}
	return out, nil
}

// A batch is as many messages as were asked for together, and no more than these
// two take: it is held in memory at once, and written in one transaction, which
// holds the single writer. As large as they let one be, it takes the writer for
// about as long as 200 ordinary messages do, and the writer is let go between
// two of them, so whoever writes to one mailbox, and whatever server it is on,
// nobody else's writes wait for longer than they always have. One message alone
// is always taken whole, since it is bounded itself (provider's MaxParts and the
// figures beside it).
const (
	// heldBytes is their text and what holds it (weigh): some four times what
	// 200 ordinary messages come to.
	heldBytes = 2 << 20
	// heldParts is their MIME parts in all: 200 messages of 25.
	heldParts = 5000
)

// fetched is what a FETCH brought of the messages asked for.
type fetched struct {
	sums []provider.Summary
	// done is how many of the messages asked for this is all there is of,
	// counted in the order they were asked for in. The rest did not fit with
	// them, and are to be asked for again.
	done int
	// mark is where the history of actions stood before the server was asked
	// (store.ActionMark): flags a person's action set after that are newer than
	// the summaries, which must not undo them.
	mark uint64
}

// fetch reads the summaries of uids, which are in the order they are wanted,
// and keeps the first ones, as many as heldBytes and heldParts take and one at
// least.
//
// at is where the UIDs are, and messages that cannot be read are left out of
// what is asked for (unreadable). A set with one more of them ends the
// connection, and the next one asks for fewer.
func (p *pass) fetch(ctx context.Context, at place, uids []imap.UID) (fetched, error) {
	h := hand{place: make(map[imap.UID]int, len(uids)), done: len(uids)}
	for i, u := range uids {
		h.place[u] = i
	}
	mark := p.m.store.ActionMark()
	asked := p.m.unreadable.readable(at, uids)
	if len(asked) == 0 {
		return fetched{done: len(uids), mark: mark}, nil
	}
	err := p.s.FetchSummaries(ctx, uidSetOf(asked), 0, func(s provider.Summary) error {
		h.take(s)
		return nil
	})
	return fetched{sums: h.sums, done: h.done, mark: mark}, p.asked(at, asked, err)
}

// hand is what is held of the messages of one FETCH while the rest of them come
// in. A server answers in an order of its own, and has to be heard to the end;
// what does not fit is let go of from the last one wanted back, so what stays
// is always the first ones, with none missing between them, and the folder's
// cursor and its highest UID say the truth once they are written.
type hand struct {
	place map[imap.UID]int // where each message asked for stands, until it came
	done  int              // nothing from this place on is held
	sums  []provider.Summary
	at    []int // the place of each of sums
	bytes int
	parts int
}

func (h *hand) take(s provider.Summary) {
	at, asked := h.place[s.UID]
	if !asked || at >= h.done {
		return
	}
	// A server that answers for one message twice is heard once.
	delete(h.place, s.UID)
	h.sums, h.at = append(h.sums, s), append(h.at, at)
	h.bytes += weigh(s)
	h.parts += len(s.Parts)
	for len(h.sums) > 1 && (h.bytes > heldBytes || h.parts > heldParts) {
		last := slices.Index(h.at, slices.Max(h.at))
		h.done = h.at[last]
		h.bytes -= weigh(h.sums[last])
		h.parts -= len(h.sums[last].Parts)
		h.sums, h.at = slices.Delete(h.sums, last, last+1), slices.Delete(h.at, last, last+1)
	}
}

// weigh is about how many bytes a summary takes: its text, and what holds it.
func weigh(s provider.Summary) int {
	const each, part = 64, 256 // of what an address or an id takes, and a part
	n := 2 * part
	text := func(list ...string) {
		for _, v := range list {
			n += len(v)
		}
	}
	for _, f := range s.Flags {
		n += each + len(f)
	}
	for _, id := range s.References {
		n += each + len(id)
	}
	if env := s.Envelope; env != nil {
		text(env.Subject, env.MessageID)
		for _, id := range env.InReplyTo {
			n += each + len(id)
		}
		for _, list := range [][]imap.Address{env.From, env.Sender, env.ReplyTo, env.To, env.Cc, env.Bcc} {
			for _, a := range list {
				n += each
				text(a.Name, a.Mailbox, a.Host)
			}
		}
	}
	for _, p := range s.Parts {
		n += part
		text(p.MIMEType, p.Encoding, p.Params["charset"], p.Disposition, p.Filename, p.ContentID)
	}
	return n
}

// nextSize is how many messages to ask for together after a FETCH of n, where
// size were allowed: as many as were taken (done) if that was not all of them,
// since the ones after them are likely as large, or else twice as many as were
// allowed, up to BatchSize.
func (o Options) nextSize(size, n, done int) int {
	if done < n {
		return done
	}
	return min(2*size, o.BatchSize)
}

// progress journals sync.progress when the initial sync has moved, at most
// every Options.ProgressEvery unless a folder just finished.
func (p *pass) progress(ctx context.Context, force bool) {
	now := p.now()
	if !force && now.Sub(p.lastProgressAt) < p.m.opts.ProgressEvery {
		return
	}
	sum, err := p.m.store.SyncSummary(ctx, p.acct.ID)
	if err != nil {
		return
	}
	pct := sum.InitialProgress()
	if pct == p.lastProgress && !p.lastProgressAt.IsZero() {
		return
	}
	p.lastProgressAt, p.lastProgress = now, pct
	err = p.m.commit(ctx, p.acct.ID, func(tx *sql.Tx) ([]events.Event, error) {
		ev, err := events.New(events.TypeSyncProgress, p.acct.ID, now, store.SyncProgress{
			AccountID: p.acct.ID, Progress: pct, FoldersSynced: sum.FoldersSynced, FoldersTotal: sum.FoldersTotal,
			Messages: sum.Messages,
		})
		if err != nil {
			return nil, err
		}
		return p.m.journal.Append(ctx, tx, []events.Event{ev})
	})
	if err != nil && ctx.Err() == nil {
		p.m.log.Debug("journaling sync progress failed", "account", p.acct.ID, "err", err)
	}
}

// sortedUnique puts what a search found in order, once each, where it is: a
// folder of millions is not held twice.
func sortedUnique(uids []imap.UID) []imap.UID {
	slices.Sort(uids)
	uids = slices.Compact(uids)
	if len(uids) > 0 && uids[0] == 0 {
		uids = uids[1:]
	}
	return uids
}
