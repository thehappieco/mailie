package main

import (
	"errors"
	"slices"
	"strings"
	"testing"
)

// account password: a mailbox's new password, which reaches the daemon from
// standard input or a prompt, and nothing else.

// refusedMailbox is GET /v1/accounts/acc_7's answer for an operator mailbox
// whose mail server refuses its password.
const refusedMailbox = `{"id":"acc_7","email":"ops@mail.example","provider":"imap","auth_kind":"password",` +
	`"state":"active","last_error":"auth_failed","password_refused":true,` +
	`"login":{"user":"ops","server":"imap.mail.example"},"sync":{"enabled":true,"running":true,"state":"backoff"}}`

// passwordReplaced is PUT /v1/accounts/acc_7/password's answer once the new
// one worked.
const passwordReplaced = `{"id":"acc_7","email":"ops@mail.example","provider":"imap","auth_kind":"password",` +
	`"state":"active","login":{"user":"ops","server":"imap.mail.example"},` +
	`"sync":{"enabled":true,"running":true,"state":"live"}}`

// newPasswordDaemon is a daemon holding that mailbox, which takes any
// password.
func newPasswordDaemon(t *testing.T) *cliDaemon {
	t.Helper()
	return newCLIDaemon(t, map[string]string{
		"GET /v1/accounts/acc_7":          refusedMailbox,
		"PUT /v1/accounts/acc_7/password": passwordReplaced,
	})
}

// givePassword runs account password with args.
func givePassword(t *testing.T, d *cliDaemon, args ...string) (stdout, stderr string, err error) {
	t.Helper()
	return captureOutput(t, func() error {
		return accountCommand(t.Context(), d.cfg, append([]string{"password"}, args...))
	})
}

// routes is what the daemon was asked, in order.
func (d *cliDaemon) routes() []string {
	var out []string
	for _, r := range d.sent() {
		out = append(out, r.route)
	}
	return out
}

func TestAccountPasswordReadsThePasswordFromStandardInputOnly(t *testing.T) {
	d := newPasswordDaemon(t)
	in := pipeStdin(t, " xyzzy plugh \r\nwhat follows is not read\n")
	stdout, stderr, err := givePassword(t, d, "acc_7")
	if err != nil {
		t.Fatalf("account password: %v", err)
	}
	if got := d.routes(); !slices.Equal(got, []string{"GET /v1/accounts/acc_7", "PUT /v1/accounts/acc_7/password"}) {
		t.Fatalf("the daemon was asked %v", got)
	}
	// As --password - reads one: its line ending alone taken off it.
	if body := d.sent()[1].body; len(body) != 1 || body["password"] != " xyzzy plugh " {
		t.Errorf("sent %v", body)
	}
	if in.Len() != len("what follows is not read\n") {
		t.Errorf("%d bytes of standard input left, want the lines after the password", in.Len())
	}
	const want = "acc_7 signs in with the new password; its sync is on; `mailserver account sync acc_7 status` " +
		"shows how far it got\n"
	if !strings.Contains(stderr, want) {
		t.Errorf("account password said %q, want %q", stderr, want)
	}
	if strings.Contains(stdout+stderr, "xyzzy") {
		t.Errorf("the password was printed: %q %q", stdout, stderr)
	}

	// None, or more than one, sends nothing past the read.
	for input, wantErr := range map[string]error{
		"": errNoPassword, "\n": errNoPassword, strings.Repeat("x", maxPasswordBytes+1): errPasswordTooLong,
	} {
		d := newPasswordDaemon(t)
		pipeStdin(t, input)
		_, _, err := givePassword(t, d, "acc_7")
		if !errors.Is(err, wantErr) || !strings.Contains(err.Error(), "nothing was changed") {
			t.Errorf("standard input of %d bytes: %v, want %v", len(input), err, wantErr)
		}
		if got := d.routes(); !slices.Equal(got, []string{"GET /v1/accounts/acc_7"}) {
			t.Errorf("standard input of %d bytes: the daemon was asked %v", len(input), got)
		}
	}
}

func TestAPasswordAsASecondArgumentIsRefusedWithoutBeingQuoted(t *testing.T) {
	d := newPasswordDaemon(t)
	for _, args := range [][]string{
		{"acc_7", "hunter2"},
		{"acc_7", "--password", "hunter2"},
		{"--password=hunter2", "acc_7"},
		{"acc_7", "-"},
		// In the id's place it would be the address of a request.
		{"hunter2"},
		{},
	} {
		in := pipeStdin(t, "another password\n")
		_, stderr, err := givePassword(t, d, args...)
		if !errors.Is(err, errAccountPasswordArgs) {
			t.Errorf("account password %q: %v, want the arguments refused", args, err)
			continue
		}
		if strings.Contains(err.Error()+stderr, "hunter2") {
			t.Errorf("the refusal quotes the password back: %v %q", err, stderr)
		}
		if !strings.Contains(err.Error(), "standard input or a prompt") {
			t.Errorf("the refusal does not say how to give the password: %v", err)
		}
		if in.Len() != len("another password\n") {
			t.Error("standard input was read for a refused argument")
		}
	}
	if sent := d.sent(); len(sent) != 0 {
		t.Errorf("the daemon was asked %d times: %v", len(sent), d.routes())
	}
}

func TestAccountPasswordRefusesAMailboxOfAProviderBeforeAsking(t *testing.T) {
	d := newCLIDaemon(t, map[string]string{
		"GET /v1/accounts/acc_9": `{"id":"acc_9","email":"ops@gmail.example","provider":"gmail","auth_kind":"oauth2",` +
			`"state":"needs_reauth","sync":{"enabled":true}}`,
	})
	// No password is typed: asking for one fails the test.
	terminalStdin(t, "")
	_, stderr, err := givePassword(t, d, "acc_9")
	if err == nil || !strings.Contains(err.Error(), "`mailserver account authorize acc_9`") ||
		!strings.Contains(err.Error(), "nothing was changed") {
		t.Errorf("account password of a provider's mailbox: %v, want it to name account authorize", err)
	}
	if strings.Contains(stderr, "Password for") {
		t.Errorf("a password was asked for: %q", stderr)
	}
	if got := d.routes(); !slices.Equal(got, []string{"GET /v1/accounts/acc_9"}) {
		t.Errorf("the daemon was asked %v", got)
	}
}

func TestThePromptNamesTheLoginAndTheServer(t *testing.T) {
	// The login may differ from the address, and the server is where the
	// password is sent.
	d := newPasswordDaemon(t)
	terminalStdin(t, "", " typed at the prompt")
	stdout, stderr, err := givePassword(t, d, "acc_7")
	if err != nil {
		t.Fatalf("account password at a terminal: %v", err)
	}
	if !strings.Contains(stderr, "Password for ops at imap.mail.example (not shown): ") {
		t.Errorf("no prompt: %q", stderr)
	}
	if strings.Contains(stdout+stderr, "typed at the prompt") {
		t.Errorf("the password was printed: %q %q", stdout, stderr)
	}
	if sent := d.sent(); len(sent) != 2 || sent[1].body["password"] != " typed at the prompt" {
		t.Errorf("the daemon was asked %v", sent)
	}
}

func TestARefusedMailboxsNoteNamesTheCommand(t *testing.T) {
	d := newCLIDaemon(t, map[string]string{
		"GET /v1/accounts": `[` + refusedMailbox + `,` + strings.ReplaceAll(passwordReplaced, "acc_7", "acc_8") + `]`,
	})
	stdout, _, err := captureOutput(t, func() error { return accountCommand(t.Context(), d.cfg, []string{"list"}) })
	if err != nil {
		t.Fatalf("account list: %v", err)
	}
	if !strings.Contains(stdout, "password refused: `mailserver account password acc_7` gives the new one") {
		t.Errorf("the refused mailbox's note does not name the command:\n%s", stdout)
	}
	// The command in place of the class of failure, and of a mailbox that is
	// refused alone.
	if strings.Contains(stdout, "auth_failed") || strings.Contains(stdout, "account password acc_8") {
		t.Errorf("account list printed:\n%s", stdout)
	}
}
