package service_test

import (
	"database/sql"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/emersion/go-imap/v2"

	"github.com/thehappieco/mailie/internal/auth"
	"github.com/thehappieco/mailie/internal/auth/authtest"
	"github.com/thehappieco/mailie/internal/provider/providertest"
	"github.com/thehappieco/mailie/internal/service"
	"github.com/thehappieco/mailie/internal/service/issuertest"
	"github.com/thehappieco/mailie/internal/workspace"
)

// wrote files a message in a mailbox's Sent folder, sent some time ago to
// those people.
func wrote(box *providertest.FakeMailbox, id string, ago time.Duration, to ...string) {
	box.CreateFolder("Sent", imap.MailboxAttrSent)
	box.Deliver("Sent", providertest.FakeMessage{
		MessageID: id + "@mail.example", Subject: "Sent " + id, From: "me@mail.example", To: to,
		InternalDate: time.Now().Add(-ago),
	})
}

// wantPeople fails the test unless p is told that the mailbox writes to
// exactly these people, in this order; none is an empty list, never an
// absent one.
func wantPeople(t *testing.T, f *fixture, what string, p service.Principal, accountID string, want ...service.Address) {
	t.Helper()
	got, err := f.svc.Correspondents(t.Context(), p, accountID)
	if err != nil {
		t.Fatalf("%s: %v", what, err)
	}
	if got.Correspondents == nil || !slices.Equal(got.Correspondents, want) {
		t.Errorf("%s: %+v, want %+v", what, got.Correspondents, want)
	}
}

// wantRefusedAsSearch fails the test unless p is refused whom the mailbox
// writes to with code, in the words a search of its messages is refused in.
func wantRefusedAsSearch(t *testing.T, f *fixture, what string, p service.Principal, accountID string, code service.Code) {
	t.Helper()
	_, search := f.svc.SearchMessages(t.Context(), p, service.SearchRequest{AccountID: accountID})
	got, err := f.svc.Correspondents(t.Context(), p, accountID)
	if service.CodeOf(err) != code || service.CodeOf(search) != code || service.MessageOf(err) != service.MessageOf(search) {
		t.Errorf("%s: %v, and searching its messages: %v, want %s in the same words", what, err, search, code)
	}
	if got.Correspondents != nil {
		t.Errorf("%s: refused, and told %+v", what, got.Correspondents)
	}
}

func TestOnlySomeoneWhoReadsAMailboxIsToldWhomItWritesTo(t *testing.T) {
	m := newMailFixture(t)
	tm := syncedTeam(t, m.fixture)
	box := providertest.NewFakeMailbox(providertest.FakeOptions{Caps: providertest.GmailCaps()})
	wrote(box, "first", 2*time.Hour, "Client <client@example.org>")
	wrote(box, "second", time.Hour, "Supplier <supplier@example.org>", "client@example.org")
	box.Deliver("INBOX", message("a", "Lunch on Friday"))
	m.index(t, tm.shared, box)

	people := []service.Address{
		{Name: "Supplier", Email: "supplier@example.org"}, {Name: "Client", Email: "client@example.org"},
	}
	wantPeople(t, m.fixture, "Ana, an owner who reads it", tm.ana, tm.shared, people...)
	wantPeople(t, m.fixture, "Bea, a member who reads it", tm.bea, tm.shared, people...)

	// A role reads nothing, sending is not reading, and whoever holds
	// nothing on it is not told it exists.
	wantRefusedAsSearch(t, m.fixture, "Carol, an admin who reads nothing", tm.carol, tm.shared, service.CodeNotAuthorized)
	tm.grant(t, tm.shared, workspace.Flags{Send: true})
	wantRefusedAsSearch(t, m.fixture, "Bea, who may only send from it", tm.bea, tm.shared, service.CodeNotAuthorized)
	eve := tm.join(t, m.fixture, "eve@example.com", workspace.RoleMember)
	wantRefusedAsSearch(t, m.fixture, "Eve, a member holding nothing", eve, tm.shared, service.CodeNotFound)
	dan := m.person(t, "dan@example.com", auth.RoleOwner)
	wantRefusedAsSearch(t, m.fixture, "Dan, outside the team", dan, tm.shared, service.CodeNotFound)
	wantRefusedAsSearch(t, m.fixture, "a mailbox nobody has", tm.ana, "acc_madeupmadeup0001", service.CodeNotFound)
}

func TestAMemberWaitingForTheKeyIsNotToldWhomTheMailboxWritesTo(t *testing.T) {
	f := newFixture(t)
	tm := newSupportTeam(t, f)
	shared, _ := tm.keyedTeamMailbox(t, f, "support@mail.example")
	cy := f.keyless(t, "cy@example.com")
	if err := f.db.Write(t.Context(), func(tx *sql.Tx) error {
		return tm.ws.AddMemberTx(t.Context(), tx, tm.id, cy.UserID, workspace.RoleMember, time.Now())
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.SetAccess(t.Context(), tm.ana, shared, cy.UserID, readFlag("")); err != nil {
		t.Fatal(err)
	}
	if a := accessOf(t, f, cy, shared); !a.Access.WaitingKey {
		t.Fatalf("Cy holds the flag and waits for the key: %+v", a.Access)
	}
	wantRefusedAsSearch(t, f, "Cy, who waits for the key", cy, shared, service.CodeNotAuthorized)
	wantPeople(t, f, "Ana, who holds the key", tm.ana, shared)
}

func TestNoKeyIsToldWhomAMailboxWritesTo(t *testing.T) {
	// Whatever it holds and whoever made it: the suggestions are for a
	// person who is writing.
	w := newIssuedWorld(t, fixtureOptions{})
	ctx := t.Context()
	issued, _ := w.issue(t, issuertest.Key{Grants: []workspace.KeyGrant{holds(w.box, true, false)}})
	own := authtest.NewWorkspaceKey(t, w.db, auth.ScopeSend, w.ws, w.ana.UserID, holds(w.box, true, false))
	ops, _ := w.ownedBox(t, service.Principal{}, "ops@mail.example", providertest.FakeOptions{Caps: providertest.GmailCaps()})
	for _, c := range []struct {
		who string
		p   service.Principal
		box string
	}{
		{"a key an issuer made", w.authenticate(t, issued), w.box},
		{"a key of Ana's workspace", w.authenticate(t, own), w.box},
		{"an instance key that reads", reader(), ops},
		{"an instance admin key", admin(), ops},
	} {
		if _, err := w.svc.SearchMessages(ctx, c.p, service.SearchRequest{AccountID: c.box}); err != nil {
			t.Fatalf("%s does not read the mailbox, so its refusal would prove nothing: %v", c.who, err)
		}
		got, err := w.svc.Correspondents(ctx, c.p, c.box)
		if service.CodeOf(err) != service.CodeNotAuthorized || !strings.Contains(service.MessageOf(err), "needs a signed-in user") {
			t.Errorf("%s: %+v, %v, want it refused as every read of a person's own is", c.who, got, err)
		}
	}
	wantPeople(t, w.fixture, "Ana herself, who has sent nothing", w.ana, w.box)
}

func TestAPausedMailboxStillSaysWhomItWritesToAndOneWithSyncOffNobody(t *testing.T) {
	m := newMailFixture(t)
	ana := m.person(t, "ana@example.com", auth.RoleMember)
	id, box := m.ownedBox(t, ana, "ana@mail.example", providertest.FakeOptions{Caps: providertest.GmailCaps()})
	m.connect(t, id)
	wantPeople(t, m.fixture, "before anything was indexed", ana, id)

	wrote(box, "first", time.Hour, "Client <client@example.org>")
	m.index(t, id, box)
	m.pause(t, ana, id)
	wantPeople(t, m.fixture, "paused, from the index it kept", ana, id, service.Address{Name: "Client", Email: "client@example.org"})

	if _, err := m.svc.WithdrawSyncConsent(t.Context(), ana); err != nil {
		t.Fatal(err)
	}
	wantPeople(t, m.fixture, "with sync off, its index deleted", ana, id)
}

func TestARemovedClosedOrWithheldMailboxIsRefusedAsItsMessagesAre(t *testing.T) {
	m := newMailFixture(t)
	tm := syncedTeam(t, m.fixture)
	shared := providertest.NewFakeMailbox(providertest.FakeOptions{Caps: providertest.GmailCaps()})
	wrote(shared, "team", time.Hour, "client@example.org")
	m.index(t, tm.shared, shared)
	own, box := m.ownedBox(t, tm.ana, "ana@mail.example", providertest.FakeOptions{Caps: providertest.GmailCaps()})
	m.connect(t, own)
	wrote(box, "own", time.Hour, "friend@example.org")
	m.index(t, own, box)
	wantPeople(t, m.fixture, "Ana's own mailbox", tm.ana, own, service.Address{Email: "friend@example.org"})

	m.removed(t, tm.ana, own)
	wantRefusedAsSearch(t, m.fixture, "her mailbox once removed, its index kept", tm.ana, own, service.CodeNotFound)

	m.closeTeam(t, tm.id)
	wantRefusedAsSearch(t, m.fixture, "a closed team's", tm.ana, tm.shared, service.CodeNotFound)
	m.reopenTeam(t, tm.id)
	wantPeople(t, m.fixture, "the team's once reopened", tm.ana, tm.shared, service.Address{Email: "client@example.org"})

	m.withholdTeams(t)
	wantRefusedAsSearch(t, m.fixture, "a withheld team's", tm.ana, tm.shared, service.CodeNotAuthorized)
}

func TestWhomAMailboxWritesToIsNeverLogged(t *testing.T) {
	m := newMailFixtureWith(t, fixtureOptions{logLevel: "debug"})
	ana := m.person(t, "ana@example.com", auth.RoleMember)
	id, box := m.ownedBox(t, ana, "ana@mail.example", providertest.FakeOptions{Caps: providertest.GmailCaps()})
	wrote(box, "first", time.Hour, "Zebrafish <zebrafish@example.org>")
	m.index(t, id, box)
	wantPeople(t, m.fixture, "Ana", ana, id, service.Address{Name: "Zebrafish", Email: "zebrafish@example.org"})
	if logs := m.logs.String(); strings.Contains(strings.ToLower(logs), "zebrafish") {
		t.Errorf("the log names somebody the mailbox writes to:\n%s", logs)
	}
}
