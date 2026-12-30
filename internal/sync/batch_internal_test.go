package sync

import (
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/emersion/go-imap/v2"

	"github.com/thehappieco/mailie/internal/provider"
)

func TestWhatIsHeldOfAFETCHIsTheFirstMessagesWantedWhateverOrderTheyComeIn(t *testing.T) {
	// A hundred messages, each with a tenth of a batch's parts, wanted from the
	// highest UID to the lowest.
	heavy := make([]provider.PartInfo, heldParts/10)
	wanted := make([]imap.UID, 100)
	for i := range wanted {
		wanted[i] = imap.UID(100 - i)
	}
	ascending := slices.Clone(wanted)
	slices.Sort(ascending)
	//nolint:gosec // G404: an order that is the same every time, not a secret
	shuffled := rand.New(rand.NewPCG(1, 2)).Perm(100)
	random := make([]imap.UID, 0, 100)
	for _, i := range shuffled {
		random = append(random, wanted[i])
	}
	for name, order := range map[string][]imap.UID{"as wanted": wanted, "the other way": ascending, "in none": random} {
		h := hand{place: map[imap.UID]int{}, done: len(wanted)}
		for i, uid := range wanted {
			h.place[uid] = i
		}
		most := 0
		for _, uid := range order {
			h.take(provider.Summary{UID: uid, Parts: heavy})
			h.take(provider.Summary{UID: uid, Parts: heavy}) // said twice
			h.take(provider.Summary{UID: 1000, Parts: heavy})
			most = max(most, len(h.sums))
		}
		held := make([]imap.UID, 0, len(h.sums))
		for _, s := range h.sums {
			held = append(held, s.UID)
		}
		slices.Sort(held)
		slices.Reverse(held)
		if !slices.Equal(held, wanted[:10]) || h.done != 10 || most != 10 {
			t.Errorf("%s: held %v, %d at the most, and said to be all of the first %d", name, held, most, h.done)
		}
	}
}

func TestWhatDoesNotComeIsNoReasonToAskAgain(t *testing.T) {
	// The server answers for two of three: the third is gone, and all three are
	// dealt with.
	h := hand{place: map[imap.UID]int{1: 0, 2: 1, 3: 2}, done: 3}
	h.take(provider.Summary{UID: 3})
	h.take(provider.Summary{UID: 1})
	if len(h.sums) != 2 || h.done != 3 {
		t.Errorf("held %d, of %d", len(h.sums), h.done)
	}
}

func TestTextWeighsAsPartsDo(t *testing.T) {
	// A few messages as large as one may be of text alone fill a batch, and one
	// larger than all a batch takes is still taken.
	large := provider.Summary{Envelope: &imap.Envelope{To: slices.Repeat([]imap.Address{
		{Name: strings.Repeat("n", 100), Mailbox: "someone", Host: "example.com"}}, provider.MaxAddresses)}}
	h := hand{place: map[imap.UID]int{}, done: 100}
	for i := range 100 {
		h.place[imap.UID(i+1)] = i
	}
	for i := range imap.UID(100) {
		large.UID = i + 1
		h.take(large)
	}
	if n := len(h.sums); n < 2 || n > 10 || h.done != n {
		t.Errorf("%d messages to %d people each are held, of %d", n, provider.MaxAddresses, h.done)
	}
	one := hand{place: map[imap.UID]int{1: 0}, done: 1}
	one.take(provider.Summary{UID: 1, Envelope: &imap.Envelope{Subject: strings.Repeat("s", heldBytes+1)}})
	if len(one.sums) != 1 || one.done != 1 {
		t.Error("a message larger than a batch was never taken")
	}
}

func TestABatchGrowsBackOnceTheMessagesAreOrdinary(t *testing.T) {
	o := Options{BatchSize: 200}
	size, got := o.nextSize(200, 200, 5), []int(nil)
	for size < 200 {
		got = append(got, size)
		size = o.nextSize(size, size, size)
	}
	if want := []int{5, 10, 20, 40, 80, 160}; !slices.Equal(got, want) || size != 200 {
		t.Errorf("after a batch of 5: %v, then %d", got, size)
	}
	// A hunt for an unreadable message asks for fewer than allowed, all of
	// which came: the batches after it are not made smaller for it.
	if size := o.nextSize(200, 8, 8); size != 200 {
		t.Errorf("after 8 asked for on purpose: %d", size)
	}
}
