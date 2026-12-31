package imap

import (
	"errors"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/thehappieco/mailie/internal/provider"
)

func TestAnAnswerIsWaitedForAsLongAsItComesAndNoLonger(t *testing.T) {
	const (
		pause    = 300 * time.Millisecond
		patience = 1500 * time.Millisecond
	)
	whole := strings.ReplaceAll(twoSummaries, "\r\n* 2", "\n* 2") + "TAG OK done\r\n"
	// inPieces says what is given it over that long, a piece at a time.
	inPieces := func(c net.Conn, what string, over time.Duration) {
		const pieces = 20
		for at := 0; at < len(what); {
			end := min(len(what), at+len(what)/pieces+1)
			if _, err := io.WriteString(c, what[at:end]); err != nil {
				return
			}
			at = end
			time.Sleep(over / pieces)
		}
	}
	for name, tc := range map[string]struct {
		say func(c net.Conn, whole string)
		// taking is how long whoever asked takes over each message.
		taking time.Duration
		want   error // nil where everything is read
		within time.Duration
	}{
		"a slow line": {
			// Three times what a server may be silent, and as go-imap has it
			// for the whole of an answer.
			say: func(c net.Conn, whole string) { inPieces(c, whole, 3*pause) },
		},
		"a server that takes its time to begin": {
			say: func(c net.Conn, whole string) {
				time.Sleep(patience + pause)
				_, _ = io.WriteString(c, whole)
			},
		},
		"somebody who takes his time over each message": {
			say: func(c net.Conn, whole string) { _, _ = io.WriteString(c, whole) }, taking: patience + pause,
		},
		"a server that stops in the middle": {
			say:  func(c net.Conn, whole string) { _, _ = io.WriteString(c, whole[:len(whole)/3]) },
			want: provider.ErrConnClosed, within: patience,
		},
		"a description that comes and comes": {
			say: func(c net.Conn, whole string) {
				at := strings.Index(whole, "Fatura")
				_, _ = io.WriteString(c, whole[:at])
				for began := time.Now(); time.Since(began) < 4*patience; {
					if _, err := io.WriteString(c, "s"); err != nil {
						return
					}
					time.Sleep(10 * time.Millisecond)
				}
			},
			want: provider.ErrUnreadable, within: 3 * patience,
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			sess := piped(t, func(w *wire) { w.pause, w.patience = pause, patience },
				func(c net.Conn, tag string) { tc.say(c, strings.ReplaceAll(whole, "TAG", tag)) })
			started, n := time.Now(), 0
			err := sess.FetchSummaries(t.Context(), uidsUpTo(100), 0, func(provider.Summary) error {
				n++
				time.Sleep(tc.taking)
				return nil
			})
			if tc.want == nil {
				if err != nil || n != 2 {
					t.Errorf("%d messages and %v", n, err)
				}
				return
			}
			if !errors.Is(err, tc.want) || errors.Is(err, provider.ErrUnreadable) != errors.Is(tc.want, provider.ErrUnreadable) {
				t.Errorf("the FETCH answered %v (class %s), want %v", err, provider.Class(err), tc.want)
			}
			if took := time.Since(started); took > tc.within {
				t.Errorf("it took %s", took)
			}
		})
	}
}
