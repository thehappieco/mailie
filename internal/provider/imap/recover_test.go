package imap

import (
	"bytes"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/thehappieco/mailie/internal/obs"
	"github.com/thehappieco/mailie/internal/provider"
)

// A panic of one connection's goroutine ends that connection, and only that
// one: the daemon serves everybody else's too.

func TestWhatComesAfterASessionClosedIsDropped(t *testing.T) {
	// What the library reads on goroutines of its own may come once the session
	// closed.
	sess, _ := newScriptedSession(t, answer)
	late := provider.IdleEvent{Kind: provider.IdleFetch}
	var reading sync.WaitGroup
	for range 4 {
		reading.Go(func() {
			for range 1000 {
				sess.push(late)
			}
		})
	}
	_ = sess.Close()
	reading.Wait()
	sess.push(late)
	for range sess.Events() { // what came before it, and then the end
	}
}

func TestAPanicOfOneConnectionsGoroutineEndsThatConnectionAndSaysSo(t *testing.T) {
	var said bytes.Buffer
	sess, _ := newScriptedSession(t, answer)
	sess.log = obs.NewLoggerTo(&said, "info", "text").With("account", "acc_1")

	err := sess.run(t.Context(), opTimeout, func() error { panic("words of a server") })
	if !errors.Is(err, provider.ErrConnClosed) {
		t.Fatalf("the command failed with %v, want a connection that closed", err)
	}
	select {
	case <-sess.Closed():
	case <-time.After(10 * time.Second):
		t.Fatal("the connection is still open")
	}
	if cause := sess.CloseCause(); !errors.Is(cause, provider.ErrConnClosed) {
		t.Errorf("CloseCause = %v", cause)
	}
	for _, want := range []string{"level=ERROR", "account=acc_1", "role=interactive", "panic_type=string", "stack="} {
		if !strings.Contains(said.String(), want) {
			t.Errorf("the log lacks %q: %s", want, said.String())
		}
	}
	if strings.Contains(said.String()+fmt.Sprintf("%+v", err), "words of a server") {
		t.Errorf("a panic's text is repeated: %s", said.String())
	}
}
