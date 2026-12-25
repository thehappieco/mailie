package api_test

import (
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/thehappieco/mailie/internal/account"
	"github.com/thehappieco/mailie/internal/auth"
)

// PUT /v1/accounts/{id}/password: a mailbox's new password (service.
// ReplacePassword), whose body is the one part of it that must go nowhere.

// putPassword sends a mailbox its new password and answers the status, the
// Retry-After header and the body as they came.
func (h *harness) putPassword(t *testing.T, token, id, body string) (status int, retryAfter, answer string) {
	t.Helper()
	resp := h.do(t, http.MethodPut, "/v1/accounts/"+id+"/password", token, body)
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return resp.StatusCode, resp.Header.Get("Retry-After"), string(raw)
}

// passwordStored is the password a mailbox has stored, opened.
func (h *harness) passwordStored(t *testing.T, id string) string {
	t.Helper()
	got, err := account.NewRepository(h.store, testKeyring(t)).Password(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func TestThePasswordRouteTakesOnlyAnAdminScope(t *testing.T) {
	h := newHarness(t, false)
	id := h.mailbox(t, h.key(t, auth.ScopeAdmin), "ops@mail.example")
	h.imap.SetPassword("hunter3")
	const body = `{"password":"hunter3"}`
	for _, scope := range []auth.Scope{auth.ScopeRead, auth.ScopeWrite, auth.ScopeSend} {
		if status, _, answer := h.putPassword(t, h.key(t, scope), id, body); status != http.StatusForbidden ||
			!strings.Contains(answer, `"not_authorized"`) || !strings.Contains(answer, "admin") {
			t.Errorf("a %s key: %d %s, want 403 naming the scope it takes", scope, status, answer)
		}
	}
	if status, _, _ := h.putPassword(t, "", id, body); status != http.StatusUnauthorized {
		t.Errorf("no credential: %d, want 401", status)
	}
	bob := h.person(t, "bob@example.com", auth.RoleMember)
	if status, _, _ := h.putPassword(t, bob, id, body); status != http.StatusNotFound {
		t.Errorf("a person giving an operator mailbox a password: %d, want 404", status)
	}
	if got := h.passwordStored(t, id); got != "hunter2" {
		t.Fatalf("a refused request stored %q", got)
	}

	// The operator's admin key, answered with the mailbox as a GET is.
	key := h.key(t, auth.ScopeAdmin)
	resp := h.do(t, http.MethodPut, "/v1/accounts/"+id+"/password", key, body)
	if resp.StatusCode != http.StatusOK {
		code, msg := decodeError(t, resp)
		t.Fatalf("an admin key: %d %s %s", resp.StatusCode, code, msg)
	}
	var replaced, read map[string]any
	decodeInto(t, resp, &replaced)
	decodeInto(t, h.do(t, http.MethodGet, "/v1/accounts/"+id, key, ""), &read)
	// But for the sync figures, as after a rename.
	delete(replaced, "sync")
	delete(read, "sync")
	if a, b := jsonOf(t, replaced), jsonOf(t, read); a != b {
		t.Errorf("the new password answered\n%s\nwhere a GET answers\n%s", a, b)
	}
	if got := h.passwordStored(t, id); got != "hunter3" {
		t.Errorf("the stored password is %q", got)
	}
}

func TestARefusedPasswordNeverEchoesTheBody(t *testing.T) {
	h := newHarness(t, false)
	ana := h.person(t, "ana@example.com", auth.RoleMember)
	id := h.mailbox(t, ana, "ana@mail.example")
	const secret = "correct horse battery"
	for name, body := range map[string]string{
		"a password the server refuses": `{"password":"` + secret + `"}`,
		"a field beside it":             `{"password":"` + secret + `","confirm":true}`,
		"a list":                        `{"password":["` + secret + `"]}`,
		"the bare password":             `"` + secret + `"`,
		"no JSON":                       secret,
		"JSON cut short":                `{"password":"` + secret,
		"one past the bound":            `{"password":"` + strings.Repeat(secret, 200) + `"}`,
		"one past the body's bound":     `{"password":"` + strings.Repeat(secret, 4000) + `"}`,
	} {
		status, retry, answer := h.putPassword(t, ana, id, body)
		if status != http.StatusBadRequest || retry != "" || !strings.Contains(answer, `"bad_request"`) {
			t.Errorf("%s: %d %s (retry %q), want 400", name, status, answer, retry)
		}
		if strings.Contains(answer, "correct") || strings.Contains(answer, "battery") {
			t.Errorf("%s: the answer quotes the password: %s", name, answer)
		}
	}
	for name, body := range map[string]string{
		"no body": "", "no password": `{}`, "null": `{"password":null}`, "an empty one": `{"password":""}`,
	} {
		if status, _, answer := h.putPassword(t, ana, id, body); status != http.StatusBadRequest {
			t.Errorf("%s: %d %s, want 400", name, status, answer)
		}
	}
	if got := h.passwordStored(t, id); got != "hunter2" {
		t.Errorf("a refused request stored %q", got)
	}
}

func TestAPasswordThatCouldNotBeCheckedSaysWhenToTryAgain(t *testing.T) {
	h := newHarness(t, false)
	ana := h.person(t, "ana@example.com", auth.RoleMember)
	id := h.mailbox(t, ana, "ana@mail.example")
	// Nothing listens there: the server is down, and says nothing of the
	// password.
	if _, err := h.store.Writer().ExecContext(t.Context(), `UPDATE accounts SET imap_port = 1 WHERE id = ?`, id); err != nil {
		t.Fatal(err)
	}
	status, retry, answer := h.putPassword(t, ana, id, `{"password":"hunter3"}`)
	if status != http.StatusInternalServerError || retry != "30" || !strings.Contains(answer, `"internal"`) ||
		!strings.Contains(answer, "upstream: ") || !strings.Contains(answer, "nothing was changed") {
		t.Errorf("a server that is down: %d %s (retry %q), want 500, upstream, in 30 s", status, answer, retry)
	}
	if strings.Contains(answer, "refused") || strings.Contains(answer, "hunter3") {
		t.Errorf("the answer blames the password or quotes it: %s", answer)
	}
	if got := h.passwordStored(t, id); got != "hunter2" {
		t.Errorf("a password nobody checked was stored: %q", got)
	}
}
