package imap

import (
	"context"
	"errors"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/thehappieco/mailie/internal/provider"
)

// comesBack runs what nobody would wait longer for than a few seconds.
func comesBack(t *testing.T, what string, fn func() error) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- fn() }()
	select {
	case err := <-done:
		return err
	case <-time.After(5 * time.Second):
		t.Fatalf("%s never came back", what)
		return nil
	}
}

func TestEveryCommandComesBackFromAServerThatLeavesItWaiting(t *testing.T) {
	appending := func(ctx context.Context, sess *session) error {
		_, err := sess.Append(ctx, "Sent", strings.NewReader("a message"), 9, nil, time.Time{})
		return err
	}
	for name, c := range map[string]struct {
		role provider.Role
		// asked is the command that gets answer, and nothing after it.
		asked, answer string
		run           func(ctx context.Context, sess *session) error
	}{
		"IDLE, never told to go ahead": {provider.RoleIdle, "IDLE", "", func(ctx context.Context, sess *session) error {
			_, err := sess.Idle(ctx)
			return err
		}},
		"IDLE, refused": {provider.RoleIdle, "IDLE", "<tag> NO not now\r\n", func(ctx context.Context, sess *session) error {
			_, err := sess.Idle(ctx)
			return err
		}},
		"APPEND, never told to go ahead": {provider.RoleInteractive, "APPEND", "", appending},
		"APPEND, refused before it":      {provider.RoleInteractive, "APPEND", "<tag> NO not now\r\n", appending},
	} {
		t.Run(name, func(t *testing.T) {
			sess := hostile{caps: "IDLE", exists: 3, say: func(conn net.Conn, tag, command string) bool {
				if !strings.HasPrefix(command, c.asked) {
					return false
				}
				_, _ = io.WriteString(conn, strings.ReplaceAll(c.answer, "<tag>", tag))
				return true
			}}.open(t, c.role)
			ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
			defer cancel()
			if err := comesBack(t, "the command", func() error { return c.run(ctx, sess) }); err == nil {
				t.Error("it did not fail")
			}
			_ = comesBack(t, "Close", sess.Close)
			closedWithin(t, sess)
			if cause := sess.CloseCause(); !errors.Is(cause, provider.ErrConnClosed) {
				t.Errorf("CloseCause = %v", cause)
			}
		})
	}
}

func TestIdleEndsWithAServerThatNeverSaysItOver(t *testing.T) {
	sess := hostile{caps: "IDLE", exists: 3, say: func(_ net.Conn, _, command string) bool {
		return command == "DONE"
	}}.open(t, provider.RoleIdle)
	idle, err := sess.Idle(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	// Whoever waits for it gives up after a time of its own, and closes.
	stopped := make(chan error, 1)
	go func() { stopped <- idle.Stop() }()
	time.Sleep(50 * time.Millisecond)
	_ = comesBack(t, "Close", sess.Close)
	if err := comesBack(t, "Stop", func() error { return <-stopped }); err == nil {
		t.Error("it ended as if the server had said so")
	}
}

func TestAConnectionClosesWhileSomebodyIsStillTakingWhatItRead(t *testing.T) {
	var all strings.Builder
	for uid := range 1000 {
		all.WriteString(described(uid+1, plainEnvelope, plainStructure, references))
	}
	sess := says(1000, "UID FETCH", all.String()).open(t, provider.RoleSync)
	busy, taken := make(chan struct{}), make(chan struct{})
	read := make(chan error, 1)
	go func() {
		first := true
		read <- sess.FetchSummaries(t.Context(), uidsUpTo(0), 0, func(provider.Summary) error {
			if first {
				first = false
				close(busy)
				<-taken
			}
			return nil
		})
	}()
	<-busy
	_ = comesBack(t, "Close", sess.Close)
	close(taken)
	if err := comesBack(t, "FetchSummaries", func() error { return <-read }); !errors.Is(err, provider.ErrConnClosed) {
		t.Errorf("FetchSummaries = %v", err)
	}
}
