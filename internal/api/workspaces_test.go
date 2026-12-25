package api_test

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/thehappieco/mailie/internal/api"
	"github.com/thehappieco/mailie/internal/auth"
	"github.com/thehappieco/mailie/internal/auth/authtest"
	"github.com/thehappieco/mailie/internal/provider/providertest"
	"github.com/thehappieco/mailie/internal/service"
	"github.com/thehappieco/mailie/internal/store/storetest"
	"github.com/thehappieco/mailie/internal/workspace"
)

func TestTheWorkspaceParameterNarrowsTheListingsToAWorkspaceTheCallerBelongsTo(t *testing.T) {
	h := newHarness(t, false)
	ana := h.person(t, "ana@example.com", auth.RoleMember)
	bob := h.person(t, "bob@example.com", auth.RoleMember)
	anas := h.mailbox(t, ana, "ana@mail.example")
	h.mailbox(t, bob, "bob@mail.example")
	anaUser, err := h.users.GetByEmail(t.Context(), "ana@example.com")
	if err != nil {
		t.Fatal(err)
	}
	bobUser, err := h.users.GetByEmail(t.Context(), "bob@example.com")
	if err != nil {
		t.Fatal(err)
	}
	hers, his := authtest.Personal(t, h.store, anaUser.ID), authtest.Personal(t, h.store, bobUser.ID)

	resp := h.do(t, http.MethodGet, "/v1/accounts?workspace="+hers, ana, "")
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("her own workspace: %d", resp.StatusCode)
	}
	var listed []struct {
		ID          string `json:"id"`
		WorkspaceID string `json:"workspace_id"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&listed); err != nil {
		t.Fatal(err)
	}
	if len(listed) != 1 || listed[0].ID != anas || listed[0].WorkspaceID != hers {
		t.Errorf("her workspace lists %+v", listed)
	}
	// Another person's workspace does not exist for her, on any listing.
	for _, path := range []string{
		"/v1/accounts?workspace=" + his,
		"/v1/messages?workspace=" + his,
		"/v1/events/wait?timeout=1&workspace=" + his,
	} {
		if resp := h.do(t, http.MethodGet, path, ana, ""); resp.StatusCode != http.StatusNotFound {
			t.Errorf("%s: %d, want 404", path, resp.StatusCode)
		}
	}
	// And a mailbox outside the workspace named is not in it.
	if resp := h.do(t, http.MethodGet, "/v1/messages?account="+anas+"&workspace="+his, ana, ""); resp.StatusCode != http.StatusNotFound {
		t.Errorf("her mailbox under bob's workspace: %d, want 404", resp.StatusCode)
	}
}

// supportTeam is Ana's team over REST: she created it with her session, Bea
// is a member who holds nothing yet, and Ana linked a mailbox into it with
// the team's consent to sync it, indexed with one message.
type supportTeam struct {
	ana, bea     string // session tokens
	anaID, beaID string
	id           string // the team
	shared       string // the team's mailbox
	message      int64  // its one indexed message
	own          string // Bea's own mailbox
}

func newSupportTeam(t *testing.T, h *harness) supportTeam {
	t.Helper()
	var tm supportTeam
	tm.ana = h.person(t, "ana@example.com", auth.RoleMember)
	tm.bea = h.person(t, "bea@example.com", auth.RoleMember)
	for email, id := range map[string]*string{"ana@example.com": &tm.anaID, "bea@example.com": &tm.beaID} {
		u, err := h.users.GetByEmail(t.Context(), email)
		if err != nil {
			t.Fatal(err)
		}
		*id = u.ID
	}
	resp := h.do(t, http.MethodPost, "/v1/workspaces", tm.ana, `{"name":"Support"}`)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("creating the team: %d", resp.StatusCode)
	}
	var team struct {
		ID string `json:"id"`
	}
	decodeInto(t, resp, &team)
	tm.id = team.ID
	if err := h.store.Write(t.Context(), func(tx *sql.Tx) error {
		return workspace.NewRepository(h.store, nil).AddMemberTx(t.Context(), tx, tm.id, tm.beaID, workspace.RoleMember, time.Now())
	}); err != nil {
		t.Fatal(err)
	}
	added := h.do(t, http.MethodPost, "/v1/accounts", tm.ana, linkAs(t, tm.ana,
		strings.TrimSuffix(h.passwordAccount(t, "support@mail.example"), "}")+
			`,"workspace_id":"`+tm.id+`","sync_consent_version":"`+service.DefaultSyncConsentVersion+`"}`))
	if added.StatusCode != http.StatusCreated {
		code, msg := decodeError(t, added)
		t.Fatalf("linking into the team: %d %s %s", added.StatusCode, code, msg)
	}
	var result struct {
		Account struct {
			ID string `json:"id"`
		} `json:"account"`
	}
	decodeInto(t, added, &result)
	tm.shared = result.Account.ID
	if resp := h.do(t, http.MethodPost, "/v1/me/sync-consent", tm.ana,
		`{"version":"`+service.DefaultSyncConsentVersion+`"}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("Ana agreeing to sync: %d", resp.StatusCode)
	}
	box := providertest.NewFakeMailbox(providertest.FakeOptions{Caps: providertest.GmailCaps()})
	uid := box.Deliver("INBOX", providertest.FakeMessage{
		MessageID: "refund-1@example.org", Subject: "Refund for order 4471", From: "client@example.org",
		To: []string{"support@mail.example"}, InternalDate: time.Now().Add(-time.Hour), Size: 4000,
	})
	storetest.IndexMailbox(t, h.store, tm.shared, box)
	tm.message = h.messageRow(t, tm.shared, uid)
	tm.own = h.mailbox(t, tm.bea, "bea@mail.example")
	return tm
}

// grant sets what Bea holds on the team's mailbox, as Ana.
func (tm supportTeam) grant(t *testing.T, h *harness, body string) {
	t.Helper()
	resp := h.do(t, http.MethodPut, "/v1/accounts/"+tm.shared+"/access/"+tm.beaID, tm.ana, sealedFor(t, h, tm.beaID, body))
	if resp.StatusCode != http.StatusOK {
		code, msg := decodeError(t, resp)
		t.Fatalf("granting %s: %d %s %s", body, resp.StatusCode, code, msg)
	}
}

func TestAMemberWithoutAGrantCannotSeeTheMailbox(t *testing.T) {
	// Over REST, the long poll and storage; the event stream has a test of
	// its own below, and MCP one in its package.
	h := newHarness(t, false)
	tm := newSupportTeam(t, h)
	routes := []string{
		"/v1/accounts/" + tm.shared,
		"/v1/accounts/" + tm.shared + "/sync",
		"/v1/accounts/" + tm.shared + "/folders",
		"/v1/accounts/" + tm.shared + "/correspondents",
		"/v1/messages?account=" + tm.shared,
		fmt.Sprintf("/v1/messages/%d", tm.message),
		fmt.Sprintf("/v1/messages/%d/raw", tm.message),
		"/v1/events/wait?timeout=1&account=" + tm.shared,
	}
	for _, path := range routes {
		if resp := h.do(t, http.MethodGet, path, tm.bea, ""); resp.StatusCode != http.StatusNotFound {
			t.Errorf("%s: %d, want 404", path, resp.StatusCode)
		}
	}
	sees := func() (listed, searched, stored bool) {
		t.Helper()
		var accounts []struct {
			ID string `json:"id"`
		}
		decodeInto(t, h.do(t, http.MethodGet, "/v1/accounts", tm.bea, ""), &accounts)
		for _, a := range accounts {
			listed = listed || a.ID == tm.shared
		}
		var page struct {
			Messages []struct {
				AccountID string `json:"account_id"`
			} `json:"messages"`
		}
		decodeInto(t, h.do(t, http.MethodGet, "/v1/messages?q=refund", tm.bea, ""), &page)
		searched = len(page.Messages) > 0
		var storage struct {
			Mailboxes []struct {
				AccountID string `json:"account_id"`
			} `json:"mailboxes"`
		}
		decodeInto(t, h.do(t, http.MethodGet, "/v1/me/storage", tm.bea, ""), &storage)
		for _, m := range storage.Mailboxes {
			stored = stored || m.AccountID == tm.shared
		}
		return listed, searched, stored
	}
	if listed, searched, stored := sees(); listed || searched || stored {
		t.Errorf("without a grant Bea lists it %v, finds its mail %v, sees its storage %v", listed, searched, stored)
	}

	// Send alone shows the card and opens nothing of the index.
	tm.grant(t, h, `{"read":false,"act":false,"send":true,"manage":false}`)
	if resp := h.do(t, http.MethodGet, "/v1/accounts/"+tm.shared, tm.bea, ""); resp.StatusCode != http.StatusOK {
		t.Errorf("her card of a mailbox she may send from: %d", resp.StatusCode)
	}
	for _, path := range routes[2:] {
		want := http.StatusForbidden
		if strings.HasPrefix(path, "/v1/messages/") {
			// A message is reached by its id alone; without read the
			// mailbox's messages do not exist for her.
			want = http.StatusNotFound
		}
		if resp := h.do(t, http.MethodGet, path, tm.bea, ""); resp.StatusCode != want {
			t.Errorf("with send alone, %s: %d, want %d", path, resp.StatusCode, want)
		}
	}
	if listed, searched, stored := sees(); !listed || searched || stored {
		t.Errorf("with send alone Bea lists it %v, finds its mail %v, sees its storage %v", listed, searched, stored)
	}

	// Read opens it all, which is what proves the refusals above were
	// about the grant.
	tm.grant(t, h, `{"read":true,"act":false,"send":true,"manage":false}`)
	for _, path := range routes {
		resp := h.do(t, http.MethodGet, path, tm.bea, "")
		switch {
		case strings.HasSuffix(path, "/folders") || strings.HasPrefix(path, "/v1/messages/"):
			// These reach the mail server, which this harness has none of:
			// past the authorization, whatever they answer then.
			if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusForbidden {
				t.Errorf("with read, %s: %d", path, resp.StatusCode)
			}
		case resp.StatusCode != http.StatusOK:
			t.Errorf("with read, %s: %d", path, resp.StatusCode)
		}
	}
	if listed, searched, stored := sees(); !listed || !searched || !stored {
		t.Errorf("with read Bea lists it %v, finds its mail %v, sees its storage %v", listed, searched, stored)
	}
}

func TestAnOwnerOrAdminSeesATeamMailboxsCardAndReadsNoneOfItOverREST(t *testing.T) {
	// Over REST, the long poll, the event stream and storage; MCP has the
	// same test in its package.
	h := newHarnessWith(t, func(h *api.Handler) { h.EventPing = 30 * time.Millisecond }, serviceOptions{})
	tm := newSupportTeam(t, h)
	carol := h.person(t, "carol@example.com", auth.RoleMember)
	carolUser, err := h.users.GetByEmail(t.Context(), "carol@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if err := h.store.Write(t.Context(), func(tx *sql.Tx) error {
		return workspace.NewRepository(h.store, nil).AddMemberTx(t.Context(), tx, tm.id, carolUser.ID, workspace.RoleAdmin, time.Now())
	}); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		path string
		want int
	}{
		{"/v1/accounts/" + tm.shared, http.StatusOK},
		{"/v1/accounts/" + tm.shared + "/sync", http.StatusOK},
		{"/v1/accounts/" + tm.shared + "/folders", http.StatusForbidden},
		{"/v1/accounts/" + tm.shared + "/correspondents", http.StatusForbidden},
		{"/v1/messages?account=" + tm.shared, http.StatusForbidden},
		{fmt.Sprintf("/v1/messages/%d", tm.message), http.StatusNotFound},
		{fmt.Sprintf("/v1/messages/%d/raw", tm.message), http.StatusNotFound},
		{"/v1/events/wait?timeout=1&account=" + tm.shared, http.StatusForbidden},
		{"/v1/events?account=" + tm.shared, http.StatusForbidden},
	} {
		resp := h.do(t, http.MethodGet, c.path, carol, "")
		if resp.StatusCode != c.want {
			t.Errorf("Carol, an admin, on %s: %d, want %d", c.path, resp.StatusCode, c.want)
		}
		if c.want == http.StatusOK {
			var body map[string]any
			decodeInto(t, resp, &body)
			raw, _ := json.Marshal(body)
			if strings.Contains(string(raw), "Refund") || strings.Contains(string(raw), "INBOX") ||
				strings.Contains(string(raw), "client@example.org") {
				t.Errorf("%s carries something the mailbox holds: %s", c.path, raw)
			}
		}
	}
	var page struct {
		Messages []json.RawMessage `json:"messages"`
	}
	decodeInto(t, h.do(t, http.MethodGet, "/v1/messages?q=refund", carol, ""), &page)
	var storage struct {
		Mailboxes []json.RawMessage `json:"mailboxes"`
		Total     struct {
			Messages int `json:"messages"`
		} `json:"total"`
	}
	decodeInto(t, h.do(t, http.MethodGet, "/v1/me/storage", carol, ""), &storage)
	if len(page.Messages) != 0 || len(storage.Mailboxes) != 0 || storage.Total.Messages != 0 {
		t.Errorf("Carol finds %d messages, and storage of %d mailboxes", len(page.Messages), len(storage.Mailboxes))
	}
	var waited struct {
		Events []struct {
			AccountID string `json:"account_id"`
		} `json:"events"`
	}
	hers := h.mailbox(t, carol, "carol@mail.example")
	stream := h.openStream(t, "/v1/events", carol, "")
	h.publish(t, mailEvent(t, tm.shared, "Refund again"), mailEvent(t, hers, "Carol's own"))
	decodeInto(t, h.do(t, http.MethodGet, "/v1/events/wait?timeout=1&since=0", carol, ""), &waited)
	for _, ev := range waited.Events {
		if ev.AccountID == tm.shared {
			t.Errorf("Carol's long poll carries an event of the team's mailbox")
		}
	}
	if f, ok := stream.next(t); !ok || f.event != "message.new" || subjectOf(t, f) != "Carol's own" {
		t.Errorf("Carol's stream carries %+v first, want her own mailbox's event", f)
	}
}

func TestRemovingAMemberRemovesTheirGrantsAndStopsTheirEventStream(t *testing.T) {
	h := newHarnessWith(t, func(h *api.Handler) { h.EventPing = 30 * time.Millisecond }, serviceOptions{})
	tm := newSupportTeam(t, h)
	tm.grant(t, h, `{"read":true,"act":false,"send":false,"manage":false}`)
	following := h.openStream(t, "/v1/events?account="+tm.shared, tm.bea, "")
	everything := h.openStream(t, "/v1/events", tm.bea, "")
	if resp := h.do(t, http.MethodGet, "/v1/events?account="+tm.shared, tm.ana, ""); resp.StatusCode != http.StatusOK {
		t.Fatalf("Ana's stream: %d", resp.StatusCode)
	}
	h.publish(t, mailEvent(t, tm.shared, "Refund"))
	for name, s := range map[string]*sseStream{"her stream of the mailbox": following, "her stream of everything": everything} {
		if f, ok := s.next(t); !ok || f.event != "message.new" || subjectOf(t, f) != "Refund" {
			t.Fatalf("%s: %+v", name, f)
		}
	}

	if resp := h.do(t, http.MethodDelete, "/v1/workspaces/"+tm.id+"/members/"+tm.beaID, tm.ana, ""); resp.StatusCode != http.StatusNoContent {
		code, msg := decodeError(t, resp)
		t.Fatalf("removing Bea: %d %s %s", resp.StatusCode, code, msg)
	}
	h.publish(t, mailEvent(t, tm.shared, "Second refund"), mailEvent(t, tm.own, "Her own"))

	// The stream that followed only the team's mailbox says so, and ends.
	if f, ok := following.next(t); !ok || f.event != "access" || f.id != "" ||
		f.data != `{"account_id":"`+tm.shared+`","read":false}` {
		t.Fatalf("after the removal the stream sent %+v", f)
	}
	if f, ok := following.next(t); !ok || f.event != "error" || !strings.Contains(f.data, `"code":"not_found"`) {
		t.Fatalf("then %+v, want the stream's end", f)
	}
	if f, ok := following.next(t); ok {
		t.Errorf("the stream went on: %+v", f)
	}
	// The one that followed everything she reads loses the mailbox and goes
	// on with her own.
	var got []string
	for len(got) < 2 {
		f, ok := everything.next(t)
		if !ok {
			t.Fatalf("her stream of everything ended after %v", got)
		}
		got = append(got, f.event)
		if f.event == "message.new" && subjectOf(t, f) != "Her own" {
			t.Errorf("her stream carried %q", subjectOf(t, f))
		}
	}
	if !slices.Contains(got, "access") || !slices.Contains(got, "message.new") {
		t.Errorf("her stream of everything sent %v", got)
	}

	// Her grants went with her place in the team.
	var directory []struct {
		Grants []struct {
			UserID string `json:"user_id"`
		} `json:"grants"`
	}
	decodeInto(t, h.do(t, http.MethodGet, "/v1/workspaces/"+tm.id+"/access", tm.ana, ""), &directory)
	for _, mb := range directory {
		for _, g := range mb.Grants {
			if g.UserID == tm.beaID {
				t.Errorf("a grant of Bea's survived her removal")
			}
		}
	}
}

func TestAnInstanceKeyReachesOnlyOperatorMailboxes(t *testing.T) {
	h := newHarness(t, true)
	tm := newSupportTeam(t, h)
	instance := h.key(t, auth.ScopeAdmin)
	operators := h.mailbox(t, instance, "ops@mail.example")

	var accounts []struct {
		ID          string `json:"id"`
		WorkspaceID string `json:"workspace_id"`
	}
	decodeInto(t, h.do(t, http.MethodGet, "/v1/accounts", instance, ""), &accounts)
	if len(accounts) != 1 || accounts[0].ID != operators || accounts[0].WorkspaceID != workspace.OperatorID {
		t.Errorf("an instance key lists %+v, want only the operator's mailbox", accounts)
	}
	for _, path := range []string{
		"/v1/accounts/" + tm.shared, "/v1/accounts/" + tm.own,
		"/v1/messages?account=" + tm.shared, fmt.Sprintf("/v1/messages/%d", tm.message),
		"/v1/accounts?workspace=" + tm.id,
	} {
		if resp := h.do(t, http.MethodGet, path, instance, ""); resp.StatusCode != http.StatusNotFound {
			t.Errorf("an instance key on %s: %d, want 404", path, resp.StatusCode)
		}
	}
	// Nor can it be restricted to a person's mailbox: it could never reach
	// it.
	resp := h.do(t, http.MethodPost, "/v1/apikeys", instance,
		`{"name":"one","scope":"read","account_ids":["`+tm.shared+`"]}`)
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("an instance key restricted to a person's mailbox: %d, want 400", resp.StatusCode)
	}
	// Administering a team reads none of its mail either.
	if resp := h.do(t, http.MethodGet, "/v1/workspaces/"+tm.id+"/access", instance, ""); resp.StatusCode != http.StatusOK {
		t.Errorf("the operator's access directory: %d", resp.StatusCode)
	}
}

func TestTheWorkspaceRoutesAreThinOverTheService(t *testing.T) {
	// One pass over every new route with the console's credential, and the
	// refusals that belong to the transport's input.
	h := newHarnessWith(t, nil, serviceOptions{publicURL: "http://localhost:5174"})
	tm := newSupportTeam(t, h)
	status := func(method, path, token, body string, want int) *http.Response {
		t.Helper()
		resp := h.do(t, method, path, token, body)
		if resp.StatusCode != want {
			code, msg := decodeError(t, resp)
			t.Fatalf("%s %s: %d %s %s, want %d", method, path, resp.StatusCode, code, msg, want)
		}
		return resp
	}
	status(http.MethodPatch, "/v1/workspaces/"+tm.id, tm.ana, `{"name":"Help desk"}`, http.StatusOK)
	status(http.MethodPatch, "/v1/workspaces/"+tm.id+"/members/"+tm.beaID, tm.ana, `{"role":"admin"}`, http.StatusOK)
	status(http.MethodPatch, "/v1/workspaces/"+tm.id+"/members/"+tm.beaID, tm.ana, `{}`, http.StatusBadRequest)
	status(http.MethodPatch, "/v1/workspaces/"+tm.id+"/members/"+tm.beaID, tm.ana, `{"role":"boss"}`, http.StatusBadRequest)
	var invite struct {
		ID  string `json:"id"`
		URL string `json:"url"`
	}
	decodeInto(t, status(http.MethodPost, "/v1/workspaces/"+tm.id+"/invites", tm.ana,
		`{"email":"carol@example.com"}`, http.StatusCreated), &invite)
	status(http.MethodDelete, "/v1/workspaces/"+tm.id+"/invites/"+invite.ID, tm.bea, "", http.StatusNoContent)
	status(http.MethodDelete, "/v1/workspaces/"+tm.id+"/invites/"+invite.ID, tm.ana, "", http.StatusNotFound)

	// An existing person accepts with their session; their key cannot.
	carol := h.person(t, "carol@example.com", auth.RoleMember)
	decodeInto(t, status(http.MethodPost, "/v1/workspaces/"+tm.id+"/invites", tm.ana,
		`{"email":"carol@example.com","role":"member"}`, http.StatusCreated), &invite)
	link, err := url.Parse(invite.URL)
	if err != nil {
		t.Fatal(err)
	}
	fragment, err := url.ParseQuery(link.Fragment)
	if err != nil {
		t.Fatal(err)
	}
	accept := fmt.Sprintf(`{"invite":%q}`, fragment.Get("invite"))
	status(http.MethodPost, "/v1/auth/invites/accept", authtest.NewKey(t, h.store, auth.ScopeAdmin), accept,
		http.StatusForbidden)
	status(http.MethodPost, "/v1/auth/invites/accept", tm.bea, accept, http.StatusForbidden)
	status(http.MethodPost, "/v1/auth/invites/accept", carol, accept, http.StatusOK)

	// Access: every flag is required, a flag list is checked, and a key
	// administers nothing. Bea is an admin now, who manages by
	// her role: manage is stored for members only.
	status(http.MethodPut, "/v1/accounts/"+tm.shared+"/access/"+tm.beaID, tm.ana, `{"read":true}`, http.StatusBadRequest)
	status(http.MethodPut, "/v1/accounts/"+tm.shared+"/access/"+tm.beaID, tm.ana,
		`{"read":true,"act":true,"send":true,"manage":true}`, http.StatusBadRequest)
	status(http.MethodPut, "/v1/accounts/"+tm.shared+"/access/"+tm.beaID, tm.ana,
		`{"read":true,"act":true,"send":true,"manage":false}`, http.StatusBadRequest)
	status(http.MethodPut, "/v1/accounts/"+tm.shared+"/access/"+tm.beaID, tm.ana,
		sealedFor(t, h, tm.beaID, `{"read":true,"act":true,"send":true,"manage":false}`), http.StatusOK)
	status(http.MethodDelete, "/v1/accounts/"+tm.shared+"/access/"+tm.beaID+"?flags=send,shout", tm.ana, "",
		http.StatusBadRequest)
	status(http.MethodDelete, "/v1/accounts/"+tm.shared+"/access/"+tm.beaID+"?flags=send", tm.ana, "",
		http.StatusNoContent)
	var created struct {
		Key string `json:"key"`
	}
	decodeInto(t, status(http.MethodPost, "/v1/workspaces/"+tm.id+"/apikeys", tm.bea, fmt.Sprintf(`{"name":"assistant",`+
		`"scope":"write","terms_version":%q}`, service.DefaultKeyTermsVersion), http.StatusCreated), &created)
	beaKey := created.Key
	status(http.MethodGet, "/v1/workspaces", beaKey, "", http.StatusOK)
	status(http.MethodGet, "/v1/workspaces/"+tm.id+"/members", beaKey, "", http.StatusForbidden)
	status(http.MethodPut, "/v1/accounts/"+tm.shared+"/access/"+tm.beaID, beaKey,
		`{"read":true,"act":false,"send":false,"manage":false}`, http.StatusForbidden)

	// The team's consent to sync its mailbox: an owner or an admin signed
	// in, on, to the current text; off, for everyone.
	status(http.MethodPut, "/v1/accounts/"+tm.shared+"/sync", tm.bea, `{"enabled":true,"version":"an-old-text"}`,
		http.StatusBadRequest)
	status(http.MethodPut, "/v1/accounts/"+tm.shared+"/sync", tm.bea, `{"version":"`+service.DefaultSyncConsentVersion+`"}`,
		http.StatusBadRequest)
	status(http.MethodPut, "/v1/accounts/"+tm.shared+"/sync", beaKey, `{"enabled":false}`, http.StatusForbidden)
	var sync struct {
		Enabled bool `json:"enabled"`
	}
	decodeInto(t, status(http.MethodPut, "/v1/accounts/"+tm.shared+"/sync", tm.bea, `{"enabled":false}`, http.StatusOK), &sync)
	if sync.Enabled {
		t.Error("the team's sync is on after Bea turned it off")
	}
	decodeInto(t, status(http.MethodPut, "/v1/accounts/"+tm.shared+"/sync", tm.ana,
		`{"enabled":true,"version":"`+service.DefaultSyncConsentVersion+`"}`, http.StatusOK), &sync)
	if !sync.Enabled {
		t.Error("the team's sync is off after Ana turned it on")
	}
	var directory []struct {
		AccountID string `json:"account_id"`
		LinkedBy  string `json:"linked_by"`
		Readers   int    `json:"readers"`
		NoReader  bool   `json:"no_reader"`
		Sync      struct {
			Enabled   bool   `json:"enabled"`
			EnabledBy string `json:"enabled_by"`
			Version   string `json:"version"`
			Current   bool   `json:"current"`
		} `json:"sync"`
	}
	decodeInto(t, status(http.MethodGet, "/v1/workspaces/"+tm.id+"/access", tm.bea, "", http.StatusOK), &directory)
	if len(directory) != 1 || directory[0].LinkedBy != tm.anaID || directory[0].Readers != 2 || directory[0].NoReader ||
		!directory[0].Sync.Enabled || directory[0].Sync.EnabledBy != tm.anaID || !directory[0].Sync.Current {
		t.Errorf("the directory: %+v", directory)
	}

	// Removing a mailbox repeats its id, or nothing goes; take-over is no
	// route any more.
	status(http.MethodDelete, "/v1/accounts/"+tm.shared, tm.ana, "", http.StatusBadRequest)
	status(http.MethodDelete, "/v1/accounts/"+tm.shared+"?confirm="+tm.own, tm.ana, "", http.StatusBadRequest)
	status(http.MethodPost, "/v1/accounts/"+tm.shared+"/take-over", tm.ana, "", http.StatusNotFound)
	status(http.MethodDelete, "/v1/workspaces/"+tm.id+"/members/"+tm.anaID, tm.ana, "", http.StatusConflict)  // the last owner
	status(http.MethodDelete, "/v1/workspaces/"+tm.id+"/members/"+tm.beaID, tm.bea, "", http.StatusForbidden) // an admin leaving
	// Only an owner removes a team's mailbox, an admin no longer.
	status(http.MethodDelete, "/v1/accounts/"+tm.shared+"?confirm="+tm.shared, tm.bea, "", http.StatusForbidden)
	status(http.MethodDelete, "/v1/accounts/"+tm.shared+"?confirm="+tm.shared, tm.ana, "", http.StatusOK)
	status(http.MethodGet, "/v1/accounts/"+tm.shared, tm.ana, "", http.StatusNotFound)
}

func TestTheOperatorClosesATeamOverRESTAndNobodyReachesItsMailboxUntilItReopens(t *testing.T) {
	h := newHarness(t, false)
	tm := newSupportTeam(t, h)
	operator := h.key(t, auth.ScopeAdmin)
	status := func(method, path, token string, want int) *http.Response {
		t.Helper()
		resp := h.do(t, method, path, token, "")
		if resp.StatusCode != want {
			code, msg := decodeError(t, resp)
			t.Fatalf("%s %s: %d %s %s, want %d", method, path, resp.StatusCode, code, msg, want)
		}
		return resp
	}
	closedAt := func(token string) int64 {
		t.Helper()
		var listed []struct {
			ID       string `json:"id"`
			ClosedAt int64  `json:"closed_at"`
		}
		decodeInto(t, status(http.MethodGet, "/v1/workspaces", token, http.StatusOK), &listed)
		for _, w := range listed {
			if w.ID == tm.id {
				return w.ClosedAt
			}
		}
		t.Fatalf("the listing has no %s", tm.id)
		return 0
	}
	routes := []string{
		"/v1/accounts/" + tm.shared,
		"/v1/accounts/" + tm.shared + "/folders",
		"/v1/accounts/" + tm.shared + "/correspondents",
		"/v1/messages?account=" + tm.shared,
	}
	for _, path := range routes {
		status(http.MethodGet, path, tm.ana, http.StatusOK)
	}

	// No person closes a team, its owner included.
	status(http.MethodPost, "/v1/workspaces/"+tm.id+"/close", tm.ana, http.StatusForbidden)
	var closed struct {
		ID       string `json:"id"`
		ClosedAt int64  `json:"closed_at"`
	}
	decodeInto(t, status(http.MethodPost, "/v1/workspaces/"+tm.id+"/close", operator, http.StatusOK), &closed)
	if closed.ID != tm.id || closed.ClosedAt == 0 {
		t.Fatalf("closing answered %+v", closed)
	}
	for _, path := range append(routes, fmt.Sprintf("/v1/messages/%d", tm.message)) {
		status(http.MethodGet, path, tm.ana, http.StatusNotFound)
	}
	var page struct {
		Messages []json.RawMessage `json:"messages"`
	}
	decodeInto(t, status(http.MethodGet, "/v1/messages?q=refund", tm.ana, http.StatusOK), &page)
	if len(page.Messages) != 0 {
		t.Errorf("a search finds %d messages of the closed team's mailbox", len(page.Messages))
	}
	if at := closedAt(tm.ana); at != closed.ClosedAt {
		t.Errorf("Ana lists the team closed at %d, want %d", at, closed.ClosedAt)
	}
	status(http.MethodGet, "/v1/workspaces/"+tm.id+"/members", tm.ana, http.StatusConflict)

	status(http.MethodPost, "/v1/workspaces/"+tm.id+"/reopen", tm.ana, http.StatusForbidden)
	status(http.MethodPost, "/v1/workspaces/"+tm.id+"/reopen", operator, http.StatusOK)
	for _, path := range routes {
		status(http.MethodGet, path, tm.ana, http.StatusOK)
	}
	if at := closedAt(tm.ana); at != 0 {
		t.Errorf("reopened, Ana lists the team closed at %d", at)
	}
}

func TestAnAdminChangingAnOwnersAccessIsAForbiddenAnswer(t *testing.T) {
	// Platform decision 0060: only an owner changes an owner's access. Bea,
	// an admin, is refused Carol's, another owner's, whatever the change;
	// Ana, an owner, changes it.
	h := newHarness(t, false)
	tm := newSupportTeam(t, h)
	h.person(t, "carol@example.com", auth.RoleMember)
	carol, err := h.users.GetByEmail(t.Context(), "carol@example.com")
	if err != nil {
		t.Fatal(err)
	}
	if err := h.store.Write(t.Context(), func(tx *sql.Tx) error {
		ws := workspace.NewRepository(h.store, nil)
		if _, err := tx.ExecContext(t.Context(), `UPDATE workspace_members SET role = 'admin' WHERE workspace_id = ? AND user_id = ?`,
			tm.id, tm.beaID); err != nil {
			return err
		}
		return ws.AddMemberTx(t.Context(), tx, tm.id, carol.ID, workspace.RoleOwner, time.Now())
	}); err != nil {
		t.Fatal(err)
	}
	refused := func(resp *http.Response, what string) {
		t.Helper()
		if resp.StatusCode != http.StatusForbidden {
			t.Fatalf("%s: %d, want 403", what, resp.StatusCode)
		}
		if code, _ := decodeError(t, resp); code != string(service.CodeNotAuthorized) {
			t.Errorf("%s: %s, want not_authorized", what, code)
		}
	}
	path := "/v1/accounts/" + tm.shared + "/access/" + carol.ID
	refused(h.do(t, http.MethodPut, path, tm.bea, `{"read":false,"act":false,"send":true,"manage":false}`),
		"Bea giving Carol send")
	if resp := h.do(t, http.MethodPut, path, tm.ana, `{"read":false,"act":false,"send":true,"manage":false}`); resp.StatusCode != http.StatusOK {
		t.Fatalf("Ana giving Carol send: %d", resp.StatusCode)
	}
	refused(h.do(t, http.MethodDelete, path+"?flags=send", tm.bea, ""), "Bea taking Carol's send")
	refused(h.do(t, http.MethodDelete, path, tm.bea, ""), "Bea taking all of Carol's access")
	if resp := h.do(t, http.MethodDelete, path, tm.ana, ""); resp.StatusCode != http.StatusNoContent {
		t.Errorf("Ana taking all of Carol's access: %d", resp.StatusCode)
	}
}
