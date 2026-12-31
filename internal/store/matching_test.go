package store_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/thehappieco/mailie/internal/store"
)

// textSearch looks for a word in the fixture's account.
func (f *indexFixture) textSearch(ctx context.Context, word string) ([]store.MessageRow, error) {
	expr, err := store.MatchQuery(word)
	if err != nil {
		return nil, err
	}
	return f.db.SearchMessages(ctx, store.MessageQuery{AccountIDs: []string{f.account}, Match: expr, Limit: 10})
}

func TestOneSearchAtATimeReadsTheFullTextIndex(t *testing.T) {
	// What one gathers there is in memory nothing here bounds: eight people
	// searching at once cost what one does, and each still gets an answer.
	f := newIndex(t)
	f.live(f.gmailFolders()["INBOX"], mail(1, "Invoice"))
	var reading, most, reads atomic.Int32
	store.WatchMatches(t, f.db, func() {
		n := reading.Add(1)
		defer reading.Add(-1)
		for m := most.Load(); n > m && !most.CompareAndSwap(m, n); m = most.Load() {
		}
		reads.Add(1)
		time.Sleep(5 * time.Millisecond) // long enough for the others to come
	})

	var searches sync.WaitGroup
	for range 8 {
		searches.Go(func() {
			if rows, err := f.textSearch(t.Context(), "invoice"); err != nil || len(rows) != 1 {
				t.Errorf("one of eight searches found %d rows: %v", len(rows), err)
			}
		})
	}
	searches.Wait()
	if most.Load() != 1 || reads.Load() != 8 {
		t.Fatalf("%d of %d searches read the full-text index at once, want 1 of 8", most.Load(), reads.Load())
	}
}

func TestSearchesThatWaitTheirTurnKeepNobodyElseWaiting(t *testing.T) {
	// One search takes long and more people than there are readers search after
	// it. A listing without text is answered meanwhile, whoever leaves stops
	// waiting, and the ones that stayed are answered once their turn comes.
	f := newIndex(t)
	f.live(f.gmailFolders()["INBOX"], mail(1, "Invoice"))
	started, goOn := make(chan struct{}, 16), make(chan struct{})
	store.WatchMatches(t, f.db, func() {
		started <- struct{}{}
		<-goOn
	})
	var searches sync.WaitGroup
	search := func(ctx context.Context, want error) {
		searches.Go(func() {
			if rows, err := f.textSearch(ctx, "invoice"); !errors.Is(err, want) || (want == nil && len(rows) != 1) {
				t.Errorf("a search found %d rows: %v, want %v", len(rows), err, want)
			}
		})
	}
	defer searches.Wait()
	release := sync.OnceFunc(func() { close(goOn) })
	defer release()

	search(t.Context(), nil)
	<-started
	leaving, leave := context.WithCancel(t.Context())
	left := make(chan struct{})
	go func() {
		defer close(left)
		if _, err := f.textSearch(leaving, "invoice"); !errors.Is(err, context.Canceled) {
			t.Errorf("a search whose caller left answered %v", err)
		}
	}()
	for range 6 {
		search(t.Context(), nil)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	time.Sleep(20 * time.Millisecond) // for the searches after the first to be waiting
	rows, err := f.db.SearchMessages(ctx, store.MessageQuery{AccountIDs: []string{f.account}, Limit: 10})
	if err != nil || len(rows) != 1 {
		t.Errorf("a listing without text, asked while searches wait, found %d rows: %v", len(rows), err)
	}
	leave()
	select {
	case <-left:
	case <-ctx.Done():
		t.Error("a search whose caller left was still waiting")
	}
	release()
}

func TestASearchThatPanicsLeavesTheFullTextIndexToTheNext(t *testing.T) {
	f := newIndex(t)
	f.live(f.gmailFolders()["INBOX"], mail(1, "Invoice"))
	fail := true
	store.WatchMatches(t, f.db, func() {
		if fail {
			fail = false
			panic("a broken read")
		}
	})
	func() {
		defer func() {
			if recover() == nil {
				t.Error("the panic went no further than the store")
			}
		}()
		_, _ = f.textSearch(t.Context(), "invoice")
	}()

	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	if rows, err := f.textSearch(ctx, "invoice"); err != nil || len(rows) != 1 {
		t.Fatalf("the search after one that panicked found %d rows: %v", len(rows), err)
	}
}

func TestASearchNarrowsFromTheFirstCharacterTyped(t *testing.T) {
	// In every script: the index makes one word of everything between two
	// spaces, or two vowel signs, so some are found only by how that begins.
	f := newIndex(t)
	f.live(f.gmailFolders()["INBOX"], mail(1, "Plan B"), mail(2, "plan-budget"), mail(3, "Élodie"), mail(4, "R2 results"),
		mail(5, "中国人民银行"), mail(6, "東京都からのお知らせ"), mail(7, "김철수님 집에서"), mail(8, "กินข้าว"), mail(9, "JR東日本"))
	for typed, want := range map[string][]string{
		"b": {"plan-budget", "Plan B"}, "B...": {"plan-budget", "Plan B"}, "plan-bu": {"plan-budget"}, "plan b": {"plan-budget", "Plan B"},
		"el": {"Élodie"}, "e\u0301l": {"Élodie"}, "r": {"R2 results"}, "中": {"中国人民银行"}, "東京": {"東京都からのお知らせ"},
		"집": {"김철수님 집에서"}, "กิ": {"กินข้าว"}, "jr": {"JR東日本"}, "lan": nil,
	} {
		if got := f.match(typed); !slices.Equal(got, want) && len(got)+len(want) != 0 {
			t.Errorf("searching %q found %v, want %v", typed, got, want)
		}
	}
}

func TestTheBeginningOfTooManyWordsIsMatchedAsAWordAndNotGathered(t *testing.T) {
	// How many there are is what everybody's senders wrote, in every mailbox.
	f := newIndex(t)
	f.live(f.gmailFolders()["INBOX"], mail(1, "Plan B"), mail(2, "budget Budget BÜDGET budget-b"), mail(3, "Bill"), mail(4, "bü"))
	for _, c := range []struct {
		typed  string
		places int // that the words it begins are in, a message's in its subject, its sender's name and their address
		want   []string
	}{
		{"b", 3 * 8, []string{"budget Budget BÜDGET budget-b", "Plan B"}},
		{"Bu", 3 * 5, []string{"bü"}},
		{"plan-BÜ", 3 * 5, nil},
		{"budget", 3 * 4, []string{"budget Budget BÜDGET budget-b"}},
		{"b\u0301ud...", 3 * 4, nil},
	} {
		m, err := store.MatchQuery(c.typed)
		if err != nil {
			t.Fatal(err)
		}
		for _, places := range []int{c.places, c.places - 1} {
			store.BoundSearches(t, places, time.Minute)
			expr, err := f.db.Expression(t.Context(), m)
			if err != nil || strings.HasSuffix(expr, `*)`) != (places == c.places) {
				t.Errorf("a search for %q that may gather %d places asks for %s: %v", c.typed, places, expr, err)
			}
		}
		if got := f.match(c.typed); !slices.Equal(got, c.want) && len(got)+len(c.want) != 0 {
			t.Errorf("searching %q, whose beginning is in too many places, found %v, want %v", c.typed, got, c.want)
		}
	}
	// What was typed is read as the index reads it only by the same tokenizer.
	if ddl := f.str(`SELECT sql FROM sqlite_schema WHERE name = 'messages_fts'`); !strings.Contains(ddl, `tokenize='unicode61 remove_diacritics 2'`) {
		t.Errorf("the index has another tokenizer than the search counts with: %s", ddl)
	}
}

func TestTheBeginningOfTooManyDifferentWordsIsMatchedAsAWord(t *testing.T) {
	// One message may have thousands of words that no other has, and to count
	// them all would take the time the search has.
	f := newIndex(t)
	f.live(f.gmailFolders()["INBOX"], mail(1, "zeb"), mail(2, "zeb1 zeb2 zeb3"), mail(3, "zebra"))
	m, err := store.MatchQuery("zeb")
	if err != nil {
		t.Fatal(err)
	}
	for _, words := range []int{5, 4} {
		store.BoundWords(t, words, 1<<20)
		expr, err := f.db.Expression(t.Context(), m)
		if err != nil || strings.HasSuffix(expr, `*)`) != (words == 5) {
			t.Errorf("a search that may count %d of 5 words asks for %s: %v", words, expr, err)
		}
	}
	if got := f.match("zeb"); !slices.Equal(got, []string{"zeb"}) {
		t.Errorf("a word that begins too many others found %v", got)
	}
}

func TestASearchThatWouldReadTooManyPlacesIsRefusedBeforeItReadsThem(t *testing.T) {
	// A word typed thirty times is read thirty times, wherever it is.
	f := newIndex(t)
	f.live(f.gmailFolders()["INBOX"], mail(1, "a a a a"), mail(2, "Invoice"))
	store.BoundWords(t, 1<<18, 3*3*4) // in its subject, its sender's name and their address
	matched := false
	store.WatchMatches(t, f.db, func() { matched = true })
	if rows, err := f.textSearch(t.Context(), "a a a"); err != nil || len(rows) != 1 || !matched {
		t.Errorf("a search that reads as many places as one may found %d rows: %v", len(rows), err)
	}
	matched = false
	if _, err := f.textSearch(t.Context(), "a.a a a"); !errors.Is(err, store.ErrMatchTooLong) || matched {
		t.Errorf("a search that would read more = %v, and it ran: %t; want ErrMatchTooLong, before it runs", err, matched)
	}
	if rows, err := f.textSearch(t.Context(), "invoice"); err != nil || len(rows) != 1 {
		t.Errorf("the search after it found %d rows: %v", len(rows), err)
	}
}

func TestASearchCountsTheMailThatArrivedSinceTheLastOne(t *testing.T) {
	f := newIndex(t)
	inbox := f.gmailFolders()["INBOX"]
	f.live(inbox, mail(1, "Budget"))
	store.BoundSearches(t, 3, time.Minute)
	if got := f.match("bud"); len(got) != 1 {
		t.Fatalf("as many places as are allowed found %v", got)
	}
	f.live(inbox, mail(2, "Budapest"))
	if got := f.match("bud"); len(got) != 0 {
		t.Errorf("more places than are allowed were gathered: %v", got)
	}
}

func TestASearchOfMoreWordsBetweenMarksThanOneMayHaveIsRefused(t *testing.T) {
	// One word to whoever typed it is as many to the index as it has marks,
	// and each is looked for beside the one before, wherever that is.
	f := newIndex(t)
	f.live(f.gmailFolders()["INBOX"], mail(1, "Invoice"))
	if _, err := f.textSearch(t.Context(), strings.Repeat("a.", store.MaxMatchTokens)); err != nil {
		t.Errorf("a search of as many words as one may have: %v", err)
	}
	if _, err := f.textSearch(t.Context(), strings.Repeat("a.", store.MaxMatchTokens+1)); !errors.Is(err, store.ErrBadMatch) {
		t.Errorf("a search of one word more = %v, want ErrBadMatch", err)
	}
	if rows, err := f.textSearch(t.Context(), "invoice"); err != nil || len(rows) != 1 {
		t.Errorf("the search after a refused one found %d rows: %v", len(rows), err)
	}
}

func TestASearchThatTakesTooLongEndsAndTheNextIsAnswered(t *testing.T) {
	f := newIndex(t)
	f.live(f.gmailFolders()["INBOX"], mail(1, "Invoice"))
	store.BoundSearches(t, 1<<20, 2*time.Second)
	slow := true
	store.WatchMatches(t, f.db, func() {
		if slow {
			slow = false
			time.Sleep(2100 * time.Millisecond)
		}
	})
	if _, err := f.textSearch(t.Context(), "invoice"); !errors.Is(err, store.ErrMatchTooLong) {
		t.Errorf("a search past its time = %v, want ErrMatchTooLong", err)
	}
	if rows, err := f.textSearch(t.Context(), "invoice"); err != nil || len(rows) != 1 {
		t.Errorf("the search after it found %d rows: %v", len(rows), err)
	}
	// Whoever left is told that they left, not that it took too long.
	ctx, leave := context.WithCancel(t.Context())
	leave()
	if _, err := f.textSearch(ctx, "invoice"); !errors.Is(err, context.Canceled) {
		t.Errorf("a search whose caller left = %v", err)
	}
}
