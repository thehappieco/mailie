package providertest

import (
	"bufio"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
)

// Relay stands between a client and an IMAP server that does nothing wrong,
// and changes what the client hears of it: for an answer no server can be made
// to give, broken in one place, or cut short where the test says.
type Relay struct {
	Addr string

	mu     sync.Mutex
	opened int
}

// End is what a relay does with a connection once it gave an answer.
type End int

const (
	// GoesOn leaves the connection as it is.
	GoesOn End = iota
	// HangsUp closes it.
	HangsUp
	// Resets drops it, and with it whatever the client has not read yet.
	Resets
)

// NewRelay starts a relay in front of the server at addr. Each whole answer to
// a command that begins with command goes through tamper, which gets the
// command, without its tag, and the answer with its tagged line, and returns
// what the client hears instead. Every other command, and its answer, passes
// as it is. tamper is called from the connections' own goroutines. The relay
// stops when the test ends.
func NewRelay(t *testing.T, addr, command string, tamper func(command string, answer []byte) ([]byte, End)) *Relay {
	t.Helper()
	//nolint:noctx // a listener makes no outbound connection
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("providertest: listen: %v", err)
	}
	r := &Relay{Addr: ln.Addr().String()}
	var relaying sync.WaitGroup
	done := make(chan struct{})
	relaying.Go(func() {
		for {
			client, err := ln.Accept()
			if err != nil {
				return
			}
			//nolint:noctx // a test server on loopback
			server, err := net.Dial("tcp", addr)
			if err != nil {
				//nolint:errcheck // the client learns of it by the connection closing
				_ = client.Close()
				continue
			}
			r.mu.Lock()
			r.opened++
			r.mu.Unlock()
			relaying.Go(func() { relay(client, server, done, command, tamper) })
		}
	})
	t.Cleanup(func() {
		close(done)
		//nolint:errcheck // tearing down a test server
		_ = ln.Close()
		relaying.Wait()
	})
	return r
}

// Opened is how many connections clients made.
func (r *Relay) Opened() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.opened
}

// relay carries one connection until either end closes it, or done is.
func relay(client, server net.Conn, done <-chan struct{}, command string, tamper func(string, []byte) ([]byte, End)) {
	var (
		once   sync.Once
		closed = make(chan struct{})
	)
	end := func() {
		once.Do(func() {
			close(closed)
			//nolint:errcheck // tearing down a test server's connection
			_ = client.Close()
			//nolint:errcheck // tearing down a test server's connection
			_ = server.Close()
		})
	}
	var both sync.WaitGroup
	defer both.Wait()
	defer end()

	// asked is the tag and the command whose answer is to be held, set before
	// the server is sent it.
	type question struct{ tag, command string }
	asked := make(chan question, 1)
	both.Go(func() {
		defer end()
		from := bufio.NewReader(client)
		for {
			line, err := from.ReadString('\n')
			if err != nil {
				return
			}
			tag, said, _ := strings.Cut(strings.TrimRight(line, "\r\n"), " ")
			if strings.HasPrefix(said, command) {
				select {
				case asked <- question{tag, said}:
				case <-closed:
					return
				}
			}
			if _, err := io.WriteString(server, line); err != nil {
				return
			}
		}
	})
	both.Go(func() {
		defer end()
		from := bufio.NewReader(server)
		var (
			held    []byte
			holding *question
		)
		for {
			line, err := from.ReadBytes('\n')
			if err != nil {
				return
			}
			if holding == nil {
				select {
				case q := <-asked:
					holding = &q
				default:
				}
			}
			ending := GoesOn
			if holding != nil {
				held = append(held, line...)
				if !strings.HasPrefix(string(line), holding.tag+" ") {
					continue
				}
				line, ending = tamper(holding.command, held)
				held, holding = nil, nil
			}
			if _, err := client.Write(line); err != nil {
				return
			}
			if tcp, ok := client.(*net.TCPConn); ok && ending == Resets {
				//nolint:errcheck // a connection that will not reset is closed all the same
				_ = tcp.SetLinger(0)
			}
			if ending != GoesOn {
				return
			}
		}
	})
	select {
	case <-closed:
	case <-done:
	}
}
