package imap

import (
	"math"
	"slices"
	"testing"

	"github.com/emersion/go-imap/v2"
)

func TestNumbersAreCountedAndWrittenOutToTheLastThereIs(t *testing.T) {
	const last = math.MaxUint32
	n := numbers{most: 4}
	if !n.add(last, last) || !n.add(last-2, last-1) || !n.add(7, 7) {
		t.Fatalf("four numbers were not taken: %v", n)
	}
	if got, want := n.uids(), []imap.UID{7, last - 2, last - 1, last}; !slices.Equal(got, want) {
		t.Errorf("they are written out as %v, want %v", got, want)
	}
	if n.add(9, 9) {
		t.Error("one more than most was taken")
	}
}
