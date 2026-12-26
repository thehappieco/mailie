package workspace_test

import (
	"slices"
	"testing"

	"github.com/thehappieco/mailie/internal/account"
	"github.com/thehappieco/mailie/internal/auth"
	"github.com/thehappieco/mailie/internal/workspace"
)

// A consent attempt that ends with what its starter may do: the mailbox that
// waited for it says so in the same write (store.EndAttemptsTx).

// authorizing sets a mailbox in state with an attempt of starter's open on it,
// connected before when connected says so.
func (f *fixture) authorizing(accountID, starter string, state account.State, connected bool) {
	f.t.Helper()
	f.exec(`UPDATE accounts SET state = ? WHERE id = ?`, string(state), accountID)
	if connected {
		f.exec(`INSERT INTO credentials(account_id, field, keyid, ciphertext, updated_at)
			VALUES (?, 'oauth_token', 1, x'01', 1)`, accountID)
	}
	f.exec(`INSERT INTO oauth_pending(state, account_id, owner_user_id, flow, redirect_uri, expires_at)
		VALUES ('st-' || ?1, ?1, ?2, 'web', 'https://c.example/oauth/return', 9999999999)`, accountID, starter)
}

// saidOfAuthorizations lists the journal's account.state entries as
// "account from>to: reason".
func (f *fixture) saidOfAuthorizations() []string {
	f.t.Helper()
	return queryAll(f.t, f, `SELECT account_id || ' ' || json_extract(payload_json, '$.previous_state') || '>' ||
		json_extract(payload_json, '$.state') || ': ' || json_extract(payload_json, '$.reason')
		FROM events WHERE type = 'account.state' ORDER BY seq`)
}

func TestAnAttemptThatEndsWithWhatItsStarterMayDoIsSaidByTheMailboxThatWaited(t *testing.T) {
	change := func(c workspace.MemberChange) func(*fixture, string, auth.User, string) {
		return func(f *fixture, teamID string, cid auth.User, _ string) {
			f.t.Helper()
			if _, err := f.ws.SetMember(f.t.Context(), teamID, cid.ID, c, nil); err != nil {
				f.t.Fatal(err)
			}
		}
	}
	for _, c := range []struct {
		name string
		// member is Cid a member holding manage on the one mailbox, not an
		// admin.
		member bool
		// mirrored is a team a directory names.
		mirrored bool
		end      func(f *fixture, teamID string, cid auth.User, waited string)
		// only is whether the change is about the one mailbox, and everyone
		// whether it is about everybody's attempts.
		only, everyone bool
	}{
		{name: "demoted", end: change(workspace.MemberChange{Role: role(workspace.RoleMember)})},
		{name: "disabled in the team", end: change(workspace.MemberChange{Status: status(workspace.StatusDisabled)})},
		{name: "removed from the team", end: func(f *fixture, teamID string, cid auth.User, _ string) {
			if err := f.ws.RemoveMember(f.t.Context(), teamID, cid.ID, nil); err != nil {
				f.t.Fatal(err)
			}
		}},
		{name: "manage set aside", member: true, only: true, end: func(f *fixture, _ string, cid auth.User, waited string) {
			f.grant(waited, cid.ID, readOnly())
		}},
		{name: "manage taken away", member: true, only: true, end: func(f *fixture, _ string, cid auth.User, waited string) {
			if _, err := f.ws.Revoke(f.t.Context(), waited, cid.ID, manageOnly(), nil); err != nil {
				f.t.Fatal(err)
			}
		}},
		{name: "the team closed", everyone: true, end: func(f *fixture, teamID string, _ auth.User, _ string) {
			if _, _, err := f.ws.SetClosed(f.t.Context(), teamID, true); err != nil {
				f.t.Fatal(err)
			}
		}},
		{name: "demoted by a directory", mirrored: true, end: func(f *fixture, teamID string, cid auth.User, _ string) {
			f.mirrorMember(teamID, cid.ID, workspace.RoleMember)
		}},
		{name: "left out by a directory", mirrored: true, end: func(f *fixture, teamID string, cid auth.User, _ string) {
			if res := f.end(teamID, cid.ID, false); res.Held {
				f.t.Fatalf("the membership was held: %+v", res)
			}
		}},
		{name: "left out in a team a directory closed", mirrored: true, end: func(f *fixture, teamID string, cid auth.User, _ string) {
			// Closed without a word of the attempt, as a team closed before
			// this was said: a change of the membership is still taken, and
			// the mailbox may say it.
			f.exec(`UPDATE workspaces SET closed_at = 900 WHERE id = ?`, teamID)
			f.end(teamID, cid.ID, false)
		}},
		{name: "held by a directory", mirrored: true, end: func(f *fixture, teamID string, cid auth.User, _ string) {
			if res := f.end(teamID, cid.ID, true); !res.Held {
				f.t.Fatalf("the membership was not held: %+v", res)
			}
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			ana, cid := f.person("ana@example.org"), f.person("cid@example.org")
			as := workspace.RoleAdmin
			if c.member {
				as = workspace.RoleMember
			}
			var teamID string
			if c.mirrored {
				teamID = mirroredTeam
				f.mirrorTeam(workspace.Mirrored{ID: teamID, Name: "Support", Version: 1})
				f.mirrorMember(teamID, ana.ID, workspace.RoleOwner)
				f.mirrorMember(teamID, cid.ID, as)
			} else {
				teamID = f.team("Support", ana, map[string]workspace.Role{cid.ID: as}).ID
			}
			waited := f.link(teamID, ana.ID, "waited@example.org").ID
			added := f.link(teamID, ana.ID, "added@example.org").ID
			works := f.link(teamID, ana.ID, "works@example.org").ID
			anas := f.link(teamID, ana.ID, "anas@example.org").ID
			// Read by Cid alone, which is what a held membership keeps.
			if c.mirrored {
				f.link(teamID, cid.ID, "cids@example.org")
			}
			if c.member {
				f.grant(waited, cid.ID, workspace.Flags{Read: true, Manage: true})
			}
			home, err := f.ws.PersonalOf(t.Context(), cid.ID)
			if err != nil {
				t.Fatal(err)
			}
			elsewhere := f.link(home.ID, cid.ID, "cid@example.org").ID
			f.authorizing(waited, cid.ID, account.StatePendingAuth, true)
			f.authorizing(added, cid.ID, account.StatePendingAuth, false)
			f.authorizing(works, cid.ID, account.StateActive, true)
			f.authorizing(anas, ana.ID, account.StatePendingAuth, true)
			f.authorizing(elsewhere, cid.ID, account.StatePendingAuth, true)
			before := len(f.saidOfAuthorizations())

			c.end(f, teamID, cid, waited)

			open := map[string]bool{waited: false, added: c.only, works: c.only, anas: !c.everyone, elsewhere: true}
			states := map[string]account.State{waited: account.StateError, added: account.StatePendingAuth,
				works: account.StateActive, anas: account.StatePendingAuth, elsewhere: account.StatePendingAuth}
			said := []string{waited + " pending_auth>error: " + account.ReasonExpired}
			if c.everyone {
				states[anas] = account.StateError
				said = append(said, anas+" pending_auth>error: "+account.ReasonExpired)
			}
			for id, want := range open {
				if got := f.count(`SELECT count(*) FROM oauth_pending WHERE account_id = ?`, id) == 1; got != want {
					t.Errorf("%s: its attempt is open: %v, want %v", id, got, want)
				}
			}
			for id, want := range states {
				a, err := f.accounts.Get(t.Context(), id)
				if err != nil {
					t.Fatal(err)
				}
				if a.State != want || (a.StateReason == account.ReasonExpired) != (want == account.StateError) {
					t.Errorf("%s is %s, %q; want %s", id, a.State, a.StateReason, want)
				}
			}
			got := f.saidOfAuthorizations()[before:]
			slices.Sort(got)
			slices.Sort(said)
			if !slices.Equal(got, said) {
				t.Errorf("journaled %q, want %q", got, said)
			}
		})
	}
}
