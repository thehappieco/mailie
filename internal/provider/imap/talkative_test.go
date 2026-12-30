package imap_test

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/thehappieco/mailie/internal/provider"
	imapprovider "github.com/thehappieco/mailie/internal/provider/imap"
)

// talkative is a submission server that answers a command with what say has for
// it, and with a plain answer where say has none: "CONNECT" is its greeting,
// "MESSAGE" the end of a message and "" a line that is no command.
func talkative(t *testing.T, say func(command string) string) (port int, messages *atomic.Int32) {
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
	messages = new(atomic.Int32)
	serve := func(c net.Conn) {
		defer func() { _ = c.Close() }()
		answer := func(command string) {
			reply := say(command)
			if reply == "" {
				reply = map[string]string{
					"CONNECT": "220 hello\r\n", "EHLO": "250-hello\r\n250 AUTH PLAIN XOAUTH2\r\n",
					"AUTH": "235 done\r\n", "DATA": "354 go ahead\r\n", "QUIT": "221 bye\r\n",
				}[command]
			}
			if reply == "" {
				reply = "250 done\r\n"
			}
			_, _ = io.WriteString(c, reply)
		}
		answer("CONNECT")
		r := bufio.NewReader(c)
		for {
			line, err := r.ReadString('\n')
			if err != nil {
				return
			}
			command, _, _ := strings.Cut(strings.TrimSpace(line), " ")
			answer(command)
			if command != "DATA" {
				continue
			}
			for line != ".\r\n" {
				if line, err = r.ReadString('\n'); err != nil {
					return
				}
			}
			messages.Add(1)
			answer("MESSAGE")
		}
	}
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			context.AfterFunc(ctx, func() { _ = c.Close() })
			go serve(c)
		}
	}()
	return ln.Addr().(*net.TCPAddr).Port, messages
}

// sendThrough sends one message through the server at port.
func sendThrough(ctx context.Context, t *testing.T, port int, oauth bool, to ...string) error {
	t.Helper()
	creds := provider.Credentials{User: "ana@mail.example", Password: "a password"}
	if oauth {
		creds = provider.Credentials{User: "ana@mail.example", Tokens: staticToken("a token")}
	}
	mb, err := imapprovider.New(provider.Config{
		Kind: provider.KindIMAP, IMAPAddr: "127.0.0.1:1", SMTPHost: "127.0.0.1", SMTPPort: port,
		SpoolDir: t.TempDir(), AllowInsecureAuth: true, Credentials: creds,
	})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := mb.Sender().Send(ctx, outgoing(to...))
		done <- err
	}()
	select {
	case err := <-done:
		return err
	case <-time.After(10 * time.Second):
		t.Fatal("the send never came back")
		return nil
	}
}

func TestASubmissionServerIsHeardOnlySoLong(t *testing.T) {
	const much = 3 << 20
	line := strings.Repeat("x", much)
	lines := func(code string) string { return strings.Repeat(code+"-more\r\n", much/10) + code + " done\r\n" }
	for name, c := range map[string]struct {
		command, reply string
		oauth          bool
		want           error
	}{
		"a greeting in one line":     {"CONNECT", "220 " + line + "\r\n", false, provider.ErrConnClosed},
		"a greeting in many":         {"CONNECT", lines("220"), false, provider.ErrConnClosed},
		"what it can do in one line": {"EHLO", "250 AUTH PLAIN " + line + "\r\n", false, provider.ErrConnClosed},
		"what it can do in many":     {"EHLO", "250-AUTH PLAIN\r\n" + lines("250"), false, provider.ErrConnClosed},
		"the answer to a recipient":  {"RCPT", lines("250"), false, provider.ErrConnClosed},
		"the answer to a login":      {"AUTH", lines("235"), false, provider.ErrConnClosed},
		"the answer to the message":  {"MESSAGE", lines("250"), false, provider.ErrOutcomeUnknown},
		"one question after another": {"AUTH", strings.Repeat("334 \r\n", much/6) + "235 done\r\n", true, provider.ErrConnClosed},
	} {
		t.Run(name, func(t *testing.T) {
			port, _ := talkative(t, func(command string) string {
				if command == c.command {
					return c.reply
				}
				return ""
			})
			if err := sendThrough(t.Context(), t, port, c.oauth, "bia@mail.example"); !errors.Is(err, c.want) {
				t.Errorf("Send = %v (class %s), want %v", err, provider.Class(err), c.want)
			}
		})
	}
}

func TestAServerWithMuchToSayTakesAMessageForAThousandPeople(t *testing.T) {
	sentence := strings.Repeat("a sentence of its own ", 22) // some 500 bytes, about as long as a reply may be
	port, messages := talkative(t, func(command string) string {
		switch command {
		case "CONNECT":
			return strings.Repeat("220-"+sentence+"\r\n", 40) + "220 " + sentence + "\r\n"
		case "RCPT", "MESSAGE":
			return "250 " + sentence + "\r\n"
		}
		return ""
	})
	to := make([]string, 1000)
	for i := range to {
		to[i] = fmt.Sprintf("person%d@mail.example", i)
	}
	if err := sendThrough(t.Context(), t, port, false, to...); err != nil || messages.Load() != 1 {
		t.Errorf("Send = %v, and the server has %d messages", err, messages.Load())
	}
}

func TestASendEndsWithItsCallerUntilItsMessageIsOnItsWay(t *testing.T) {
	for _, command := range []string{"CONNECT", "EHLO", "AUTH", "MAIL", "RCPT", "DATA"} {
		t.Run(command, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			port, messages := talkative(t, func(got string) string {
				if got == command {
					cancel()
					<-t.Context().Done() // and nothing more is said
				}
				return ""
			})
			started := time.Now()
			err := sendThrough(ctx, t, port, false, "bia@mail.example")
			if !errors.Is(err, provider.ErrConnClosed) || messages.Load() != 0 {
				t.Errorf("Send = %v (class %s), and the server has %d messages", err, provider.Class(err), messages.Load())
			}
			if took := time.Since(started); took > 5*time.Second {
				t.Errorf("it took %s", took)
			}
		})
	}
	t.Run("a message it has", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		port, messages := talkative(t, func(got string) string {
			if got == "MESSAGE" {
				cancel()
				time.Sleep(50 * time.Millisecond)
			}
			return ""
		})
		if err := sendThrough(ctx, t, port, false, "bia@mail.example"); err != nil || messages.Load() != 1 {
			t.Errorf("Send = %v, and the server has %d messages", err, messages.Load())
		}
	})
}
