package imap

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"strings"
	"testing"

	"github.com/thehappieco/mailie/internal/provider"
)

// hostile is a mail server on loopback that says what a test tells it to, over
// a real connection. It signs anybody in, opens any folder and logs out; every
// command goes to say first, which writes what it likes and answers whether it
// took the command.
type hostile struct {
	greeting string
	caps     string
	exists   uint32
	whose    string // the workspace its mailbox is in
	say      func(c net.Conn, tag, command string) bool
}

func (h hostile) listen(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(t.Context())
	t.Cleanup(func() {
		stop()
		_ = ln.Close()
	})
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			context.AfterFunc(ctx, func() { _ = c.Close() })
			go h.serve(c)
		}
	}()
	return ln.Addr().String()
}

func (h hostile) serve(c net.Conn) {
	defer func() { _ = c.Close() }()
	caps := "IMAP4rev1"
	if h.caps != "" {
		caps += " " + h.caps
	}
	greeting := h.greeting
	if greeting == "" {
		greeting = "* OK [CAPABILITY " + caps + "] hello\r\n"
	}
	if _, err := fmt.Fprint(c, greeting); err != nil {
		return
	}
	r := bufio.NewReader(c)
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		tag, command, _ := strings.Cut(strings.TrimRight(line, "\r\n"), " ")
		if h.say != nil && h.say(c, tag, command) {
			continue
		}
		name, _, _ := strings.Cut(command, " ")
		switch name {
		case "CAPABILITY":
			fmt.Fprintf(c, "* CAPABILITY %s\r\n%s OK done\r\n", caps, tag)
		case "SELECT", "EXAMINE":
			fmt.Fprintf(c, "* %d EXISTS\r\n* OK [UIDVALIDITY 1] valid\r\n* OK [UIDNEXT 1000] next\r\n%s OK done\r\n", h.exists, tag)
		case "IDLE":
			fmt.Fprint(c, "+ idling\r\n")
		case "DONE":
		case "LOGOUT":
			fmt.Fprintf(c, "* BYE\r\n%s OK done\r\n", tag)
			return
		default:
			fmt.Fprintf(c, "%s OK done\r\n", tag)
		}
	}
}

// open signs in to the server and, for a role that reads, opens INBOX.
func (h hostile) open(t *testing.T, role provider.Role) *session {
	t.Helper()
	mb, err := New(provider.Config{
		Kind: provider.KindIMAP, IMAPAddr: h.listen(t), SpoolDir: t.TempDir(), AllowInsecureAuth: true,
		Credentials: provider.Credentials{User: "ana@mail.example", Password: "a password"},
		Whose:       h.whose,
	})
	if err != nil {
		t.Fatal(err)
	}
	opened, err := mb.Open(t.Context(), role)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = opened.Close() })
	sess, ok := opened.(*session)
	if !ok {
		t.Fatalf("Open returned a %T", opened)
	}
	if h.exists > 0 {
		if _, err := sess.Select(t.Context(), "INBOX", true, 0); err != nil {
			t.Fatal(err)
		}
	}
	return sess
}
