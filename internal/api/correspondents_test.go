package api_test

import (
	"io"
	"net/http"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"

	"github.com/thehappieco/mailie/internal/auth"
	"github.com/thehappieco/mailie/internal/auth/authtest"
	"github.com/thehappieco/mailie/internal/provider/providertest"
	"github.com/thehappieco/mailie/internal/service"
	"github.com/thehappieco/mailie/internal/store/storetest"
)

func TestCorrespondentsAreAnsweredToThePersonWhoReadsTheMailboxAlone(t *testing.T) {
	engine := newLendingEngine()
	h := newHarnessWith(t, nil, serviceOptions{sync: engine})
	ana := authtest.NewUser(t, h.store, "ana@example.com", auth.RoleMember)
	token := authtest.SignIn(t, h.users, "ana@example.com")
	if _, _, err := h.store.GrantSyncConsent(t.Context(), ana.ID, service.DefaultSyncConsentVersion); err != nil {
		t.Fatal(err)
	}
	const id = "acc_00000000000000e1"
	box := h.fakeMailbox(t, engine, id, ana.ID, "ana@mail.example")
	path := "/v1/accounts/" + id + "/correspondents"
	want := func(what, body string) {
		t.Helper()
		resp := h.do(t, http.MethodGet, path, token, "")
		raw, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != http.StatusOK || string(raw) != body {
			t.Errorf("%s: %d %s, want 200 %s", what, resp.StatusCode, raw, body)
		}
		if got := resp.Header.Get("Cache-Control"); got != "no-store" {
			t.Errorf("%s: Cache-Control %q, want no-store", what, got)
		}
	}
	want("before anything was indexed", `{"correspondents":[]}`)

	box.CreateFolder("Sent", imap.MailboxAttrSent)
	box.Deliver("Sent", providertest.FakeMessage{
		MessageID: "first@mail.example", Subject: "Lunch", From: "ana@mail.example",
		To: []string{"Bruno Dias <bruno@example.org>"}, InternalDate: time.Now().Add(-2 * time.Hour),
	})
	box.Deliver("Sent", providertest.FakeMessage{
		MessageID: "second@mail.example", Subject: "Dinner", From: "ana@mail.example",
		To: []string{"carla@example.org"}, Cc: []string{"bruno@example.org"}, InternalDate: time.Now().Add(-time.Hour),
	})
	storetest.IndexMailbox(t, h.store, id, box)
	want("after two messages", `{"correspondents":[{"name":"","email":"carla@example.org"},{"name":"Bruno Dias","email":"bruno@example.org"}]}`)

	// Ana's key reads the mailbox, which is what proves its refusal below is
	// about being a key.
	key := h.createKey(t, token, authtest.Personal(t, h.store, ana.ID), keyBody("read", holding(id, true, false, false))).Key
	if resp := h.do(t, http.MethodGet, "/v1/messages?account="+id, key, ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("her key searching the mailbox: %d", resp.StatusCode)
	}
	bob := h.person(t, "bob@example.com", auth.RoleOwner)
	for _, c := range []struct {
		what, path, token string
		status            int
		code              string
	}{
		{"with a parameter", path + "?q=bruno", token, http.StatusBadRequest, "bad_request"},
		{"with no credential", path, "", http.StatusUnauthorized, "unauthorized"},
		{"with one nobody has", path, "not-a-session-token", http.StatusUnauthorized, "unauthorized"},
		{"with her key", path, key, http.StatusForbidden, "not_authorized"},
		{"with an instance key", path, h.key(t, auth.ScopeRead), http.StatusForbidden, "not_authorized"},
		{"as somebody else", path, bob, http.StatusNotFound, "not_found"},
		{"of a mailbox nobody has", "/v1/accounts/acc_0000000000000000/correspondents", token, http.StatusNotFound, "not_found"},
	} {
		resp := h.do(t, http.MethodGet, c.path, c.token, "")
		if code, msg := decodeError(t, resp); resp.StatusCode != c.status || code != c.code {
			t.Errorf("%s: %d %s %q, want %d %s", c.what, resp.StatusCode, code, msg, c.status, c.code)
		}
	}
}
