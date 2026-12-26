package providertest

import (
	"bufio"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode"
)

// ScriptedIMAP is an IMAP server on loopback that says exactly what a test
// tells it to, for what IMAPServer cannot be made to do: refuse a login by
// repeating it, or take one and never speak again.
type ScriptedIMAP struct {
	Addr string

	mu   sync.Mutex
	open int
	seen []string
}

// NewScriptedIMAP starts a server that greets with greeting and answers each
// command with what answer returns for its tag and the rest of its line, the
// tagged completion included. An empty answer is silence: the server goes on
// reading and says nothing. One that begins with a goodbye (* BYE) ends the
// connection. It stops when the test ends.
func NewScriptedIMAP(t *testing.T, greeting string, answer func(tag, command string) string) *ScriptedIMAP {
	t.Helper()
	//nolint:noctx // a listener makes no outbound connection
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("providertest: listen: %v", err)
	}
	s := &ScriptedIMAP{Addr: ln.Addr().String()}
	var serving sync.WaitGroup
	done := make(chan struct{})
	serving.Go(func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			serving.Go(func() { s.serve(conn, done, greeting, answer) })
		}
	})
	t.Cleanup(func() {
		close(done)
		//nolint:errcheck // tearing down a test server
		_ = ln.Close()
		serving.Wait()
	})
	return s
}

func (s *ScriptedIMAP) serve(conn net.Conn, done <-chan struct{}, greeting string, answer func(tag, command string) string) {
	s.count(1)
	defer s.count(-1)
	gone := make(chan struct{})
	defer close(gone)
	go func() {
		select {
		case <-done:
		case <-gone:
		}
		//nolint:errcheck // tearing down a test server's connection
		_ = conn.Close()
	}()
	if _, err := io.WriteString(conn, greeting+"\r\n"); err != nil {
		return
	}
	r := bufio.NewReader(conn)
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		tag, command, _ := strings.Cut(strings.TrimRight(line, "\r\n"), " ")
		s.mu.Lock()
		s.seen = append(s.seen, command)
		s.mu.Unlock()
		said := answer(tag, command)
		if _, err := io.WriteString(conn, said); err != nil || strings.HasPrefix(said, "* BYE") {
			return
		}
	}
}

func (s *ScriptedIMAP) count(by int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.open += by
}

// Commands is every command received, in order, without its tag.
func (s *ScriptedIMAP) Commands() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.seen...)
}

// WaitClosed fails the test unless every client has closed its connection
// within a few seconds.
func (s *ScriptedIMAP) WaitClosed(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		s.mu.Lock()
		open := s.open
		s.mu.Unlock()
		if open == 0 {
			return
		}
		if time.Now().After(deadline) {
			t.Errorf("the client left %d connections open", open)
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// RepeatsLogin answers as a server that refuses a login by repeating the
// whole command, password included, in a tagged NO or BAD, as status says.
func RepeatsLogin(status string) func(tag, command string) string {
	return func(tag, command string) string {
		if strings.HasPrefix(command, "LOGIN") {
			return tag + " " + status + " Command not allowed here: " + command + "\r\n"
		}
		return tag + " OK done\r\n"
	}
}

// PartsOf is every run of letters and digits of secret found in text, in
// either case: what a test looks for where a password may come back quoted,
// escaped, cut or in capitals.
func PartsOf(secret, text string) []string {
	var found []string
	text = strings.ToLower(text)
	for _, part := range strings.FieldsFunc(secret, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) }) {
		if strings.Contains(text, strings.ToLower(part)) {
			found = append(found, part)
		}
	}
	return found
}
