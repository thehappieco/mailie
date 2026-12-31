package store_test

import (
	"context"
	"errors"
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
