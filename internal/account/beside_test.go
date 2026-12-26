package account_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/thehappieco/mailie/internal/account"
	"github.com/thehappieco/mailie/internal/auth"
	"github.com/thehappieco/mailie/internal/auth/authtest"
	"github.com/thehappieco/mailie/internal/provider"
	"github.com/thehappieco/mailie/internal/store"
	"github.com/thehappieco/mailie/internal/workspace"
)

// What an add says of the mailbox's key, and what an extension keeps beside
// the mailbox it adds.

func TestALinkWithoutAKeyIsRefusedUnlessItSaysSo(t *testing.T) {
	// A caller that forgot the key must not leave a mailbox that anybody in
	// its workspace reads by a flag alone; one that means it says so.
	const address, password = "ana@icloud.com", "abcd-efgh-ijkl-mnop"
	registry, repo, db := keyRegistry(t, address, password)
	ws := workspace.NewRepository(db, nil)
	ana := authtest.NewUser(t, db, "ana@example.org", auth.RoleMember)
	key := authtest.LinkKey(t)

	for _, link := range []account.AddRequest{
		// The password is wrong: were it asked, the server would refuse it
		// before anything else did.
		{Email: address, Provider: provider.KindIMAP, ICloud: true, Password: "never sent", LinkerID: ana.ID},
		{Email: "ana@gmail.com", Provider: provider.KindGmail, Flow: account.FlowPasted, LinkerID: ana.ID},
	} {
		if _, _, err := registry.Add(t.Context(), link); !errors.Is(err, account.ErrNoLinkKey) {
			t.Errorf("%s with no key and no word of it: %v, want ErrNoLinkKey", link.Email, err)
		}
		both := link
		both.Key, both.Keyless = &key, true
		if _, _, err := registry.Add(t.Context(), both); !errors.Is(err, account.ErrKeyBesideKeyless) {
			t.Errorf("%s with a key, said to have none: %v, want ErrKeyBesideKeyless", link.Email, err)
		}
		if n := countOf(t, db, `SELECT count(*) FROM accounts`); n != 0 {
			t.Fatalf("%s: %d mailboxes stored by links that were refused", link.Email, n)
		}
	}
	for _, link := range []account.AddRequest{
		{Email: address, Provider: provider.KindIMAP, ICloud: true, Password: password, LinkerID: ana.ID, Keyless: true},
		{Email: "ana@gmail.com", Provider: provider.KindGmail, Flow: account.FlowPasted, LinkerID: ana.ID, Keyless: true},
	} {
		created, _, err := registry.Add(t.Context(), link)
		if err != nil {
			t.Fatalf("%s said to have no key: %v", link.Email, err)
		}
		if _, err := ws.CurrentKey(t.Context(), created.ID); !errors.Is(err, workspace.ErrKeyless) {
			t.Errorf("%s has a key: %v", link.Email, err)
		}
	}
	// Its linker reads both by the flag, as any mailbox without a key.
	readable, err := repo.ListVisible(t.Context(), account.Visibility{UserID: ana.ID, Need: workspace.Flags{Read: true}})
	if err != nil || len(readable) != 2 {
		t.Errorf("ana reads %d mailboxes (%v), want both", len(readable), err)
	}

	// A link's return, before its code is spent: the link stays for a return
	// that says what it means.
	f := newLinkFixture(t)
	bea := f.person("bea@example.test")
	f.names(provider.KindGmail, "bea@gmail.com")
	link, flow := f.start(bea.ID, provider.KindGmail, "")
	back := account.Redirect{Code: "the-code", State: flow.State}
	if _, err := f.registry.CompleteLink(t.Context(), back, bea.ID, account.LinkCompletion{}); !errors.Is(err, account.ErrNoLinkKey) {
		t.Errorf("a return with no key and no word of it: %v, want ErrNoLinkKey", err)
	}
	if _, err := f.registry.CompleteLink(t.Context(), back, bea.ID, account.LinkCompletion{Key: &key, Keyless: true}); !errors.Is(err, account.ErrKeyBesideKeyless) {
		t.Errorf("a return with a key, said to have none: %v, want ErrKeyBesideKeyless", err)
	}
	if got, err := f.repo.Link(t.Context(), link.ID, bea.ID); err != nil || got.State != account.LinkWaiting || f.idp.exchangeCount() != 0 {
		t.Fatalf("after the returns refused, the link is %+v (%v), exchanged %d times", got, err, f.idp.exchangeCount())
	}
	created, err := f.registry.CompleteLink(t.Context(), back, bea.ID, account.LinkCompletion{Keyless: true})
	if err != nil {
		t.Fatalf("a return said to have no key: %v", err)
	}
	if _, err := f.ws.CurrentKey(t.Context(), created.ID); !errors.Is(err, workspace.ErrKeyless) {
		t.Errorf("the link's mailbox has a key: %v", err)
	}
}

func TestAMailboxAndWhatIsKeptBesideItCommitTogether(t *testing.T) {
	// What is kept beside a mailbox says that it was added: kept without the
	// mailbox it is a lie, and a mailbox without it one nobody shows.
	const address, password = "ana@icloud.com", "abcd-efgh-ijkl-mnop"
	registry, _, db := keyRegistry(t, address, password)
	ana := authtest.NewUser(t, db, "ana@example.org", auth.RoleMember)
	tables := []string{"accounts", "credentials", "mailbox_keys", "mailbox_access", "events", "oauth_pending", "extension_state"}
	held := func() []int {
		var n []int
		for _, table := range tables {
			n = append(n, countOf(t, db, `SELECT count(*) FROM `+table))
		}
		return n
	}
	before := held()
	failed := errors.New("a mistake of the extension's")
	good := store.ExtensionPut{Extension: "beside", Key: "first", Value: []byte("1")}

	for _, link := range []account.AddRequest{
		{Email: address, Provider: provider.KindIMAP, ICloud: true, Password: password, LinkerID: ana.ID},
		{Email: "ana@gmail.com", Provider: provider.KindGmail, Flow: account.FlowPasted, LinkerID: ana.ID},
	} {
		key := authtest.LinkKey(t)
		link.Key = &key
		for _, c := range []struct {
			name   string
			beside account.Beside
			want   error // nil is a panic
		}{
			{"it fails", func(account.Added) ([]store.ExtensionPut, error) { return []store.ExtensionPut{good}, failed }, failed},
			{"a key out of bounds", func(account.Added) ([]store.ExtensionPut, error) {
				return []store.ExtensionPut{good, {Extension: "beside", Key: strings.Repeat("k", store.MaxExtensionStateKey+1)}}, nil
			}, store.ErrExtensionState},
			{"a value out of bounds", func(account.Added) ([]store.ExtensionPut, error) {
				return []store.ExtensionPut{good, {Extension: "beside", Key: "k", Value: make([]byte, store.MaxExtensionStateValue+1)}}, nil
			}, store.ErrExtensionState},
			{"it panics", func(account.Added) ([]store.ExtensionPut, error) { panic("made up") }, nil},
		} {
			link.Beside = c.beside
			err := func() (err error) {
				defer func() {
					if p := recover(); (p != nil) != (c.want == nil) {
						t.Errorf("%s, %s: recovered %v", link.Email, c.name, p)
					}
				}()
				_, _, err = registry.Add(t.Context(), link)
				return err
			}()
			if !errors.Is(err, c.want) {
				t.Errorf("%s, %s: %v, want %v", link.Email, c.name, err, c.want)
			}
			if got := held(); !slices.Equal(got, before) {
				t.Fatalf("%s, %s: %v hold %v, want %v", link.Email, c.name, tables, got, before)
			}
		}
	}

	for _, link := range []account.AddRequest{
		{Email: address, Provider: provider.KindIMAP, ICloud: true, Password: password, LinkerID: ana.ID, Keyless: true},
		{Email: "ana@gmail.com", Provider: provider.KindGmail, Flow: account.FlowPasted, LinkerID: ana.ID, Keyless: true},
	} {
		mailboxes := countOf(t, db, `SELECT count(*) FROM accounts`)
		asked := 0
		link.Beside = func(a account.Added) ([]store.ExtensionPut, error) {
			asked++
			// In the transaction that creates the mailbox, which nobody else
			// sees yet.
			if n := countOf(t, db, `SELECT count(*) FROM accounts`); n != mailboxes {
				t.Errorf("%s: it was asked once the mailbox was there", link.Email)
			}
			return []store.ExtensionPut{{Extension: "beside", Key: "added/" + a.AccountID, Value: []byte(a.WorkspaceID)}}, nil
		}
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		created, _, err := registry.Add(ctx, link)
		cancel()
		if err != nil {
			t.Fatalf("%s: %v", link.Email, err)
		}
		value, ok, err := db.ExtensionState(t.Context(), "beside", "added/"+created.ID)
		if err != nil || !ok || string(value) != created.WorkspaceID || asked != 1 {
			t.Errorf("%s: beside it is %q (%v, %v), asked %d times", link.Email, value, ok, err, asked)
		}
	}
}

func TestWhatIsKeptBesideAMailboxNamesTheWorkspaceItWentInto(t *testing.T) {
	// The request may leave the workspace to be the person's own, which only
	// the transaction that creates the mailbox resolves.
	const address, password = "ana@icloud.com", "abcd-efgh-ijkl-mnop"
	registry, _, db := keyRegistry(t, address, password)
	ana := authtest.NewUser(t, db, "ana@example.org", auth.RoleMember)
	team, err := workspace.NewRepository(db, nil).CreateTeam(t.Context(), "Support", ana.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ name, linker, workspace, kind string }{
		{"her own, unnamed", ana.ID, "", "personal"},
		{"a team's", ana.ID, team.ID, "team"},
		{"the operator's, unnamed", "", "", "operator"},
	} {
		var added []account.Added
		created, _, err := registry.Add(t.Context(), account.AddRequest{
			Email: address, Provider: provider.KindIMAP, ICloud: true, Password: password,
			LinkerID: c.linker, WorkspaceID: c.workspace, Keyless: c.linker != "",
			Beside: func(a account.Added) ([]store.ExtensionPut, error) {
				added = append(added, a)
				return nil, nil
			},
		})
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if want := (account.Added{AccountID: created.ID, WorkspaceID: created.WorkspaceID, At: created.CreatedAt}); !slices.Equal(added, []account.Added{want}) {
			t.Errorf("%s: it was told of %+v, want %+v", c.name, added, want)
		}
		if n := countOf(t, db, `SELECT count(*) FROM accounts a JOIN workspaces w ON w.id = a.workspace_id
			WHERE a.id = ? AND w.id = ? AND w.kind = ?`, added[0].AccountID, added[0].WorkspaceID, c.kind); n != 1 {
			t.Errorf("%s: %+v names another workspace than the mailbox's", c.name, added[0])
		}
	}
}
