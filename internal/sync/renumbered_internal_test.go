package sync

import (
	"slices"
	"testing"
	"time"
)

func TestAFolderThatKeepsBeingRenumberedIsLeftForUpToSixHours(t *testing.T) {
	now := time.Date(2026, 12, 30, 9, 0, 0, 0, time.UTC)
	w := &worker{m: &Manager{opts: Options{Now: func() time.Time { return now }}.withDefaults()}, renumberings: map[int64]renumbering{}}
	var waits []time.Duration
	for range 10 {
		left := w.renumbered(1)
		waits = append(waits, left)
		now = now.Add(left + time.Minute)
	}
	m := time.Minute
	if want := []time.Duration{0, 5 * m, 10 * m, 20 * m, 40 * m, 80 * m, 160 * m, 320 * m, 360 * m, 360 * m}; !slices.Equal(waits, want) {
		t.Errorf("the waits are %v, want %v", waits, want)
	}
	if left := w.renumbered(2); left != 0 {
		t.Errorf("another folder is left for %s", left)
	}
	// Exchange, now and then.
	now = now.Add(2 * time.Hour)
	if left := w.renumbered(1); left != 0 {
		t.Errorf("after two hours as it was, the folder is left for %s", left)
	}
}
