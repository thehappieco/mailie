package service_test

import (
	"database/sql"
	"encoding/json"
	"testing"
	"time"

	"github.com/thehappieco/mailie/internal/account"
	"github.com/thehappieco/mailie/internal/auth"
	"github.com/thehappieco/mailie/internal/service"
	"github.com/thehappieco/mailie/internal/workspace"
)

func TestATeamHearsAtOnceThatAnAuthorizationEndedWithWhoStartedIt(t *testing.T) {
	// Cid started authorizing the team's mailbox again, and may not finish
	// it any more. Ana's open stream says that it has to be authorized
	// again, with nothing else happening: not at the next start, and not at
	// the next event of somebody else's.
	const shared = "acc_00000000000000aa"
	member, disabled := string(workspace.RoleMember), string(workspace.StatusDisabled)
	for _, c := range []struct {
		name string
		end  func(f *fixture, tm supportTeam, cid service.Principal) error
	}{
		{"demoted", func(f *fixture, tm supportTeam, cid service.Principal) error {
			_, err := f.svc.SetMember(t.Context(), tm.ana, tm.id, cid.UserID, service.MemberRequest{Role: &member})
			return err
		}},
		{"disabled in the team", func(f *fixture, tm supportTeam, cid service.Principal) error {
			_, err := f.svc.SetMember(t.Context(), tm.ana, tm.id, cid.UserID, service.MemberRequest{Status: &disabled})
			return err
		}},
		{"removed from the team", func(f *fixture, tm supportTeam, cid service.Principal) error {
			return f.svc.RemoveMember(t.Context(), tm.ana, tm.id, cid.UserID)
		}},
		{"disabled", func(f *fixture, _ supportTeam, _ service.Principal) error {
			_, err := f.svc.DisableUser(t.Context(), admin(), service.CloseUserRequest{Email: "cid@example.com"})
			return err
		}},
		{"suspended", func(f *fixture, _ supportTeam, cid service.Principal) error {
			_, err := f.svc.SuspendPerson(t.Context(), cid.UserID)
			return err
		}},
		{"deleted", func(f *fixture, _ supportTeam, _ service.Principal) error {
			_, err := f.svc.DeleteUser(t.Context(), admin(), service.CloseUserRequest{Email: "cid@example.com"})
			return err
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			f.repo.PublishTo(f.bus)
			tm := newSupportTeam(t, f)
			cid := f.person(t, "cid@example.com", auth.RoleMember)
			if err := f.db.Write(t.Context(), func(tx *sql.Tx) error {
				return tm.ws.AddMemberTx(t.Context(), tx, tm.id, cid.UserID, workspace.RoleAdmin, time.Now())
			}); err != nil {
				t.Fatal(err)
			}
			tm.link(t, f, shared, "support@mail.example")
			f.exec(t, `UPDATE accounts SET state = 'pending_auth', auth_kind = 'oauth2' WHERE id = ?`, shared)
			f.exec(t, `INSERT INTO credentials(account_id, field, keyid, ciphertext, updated_at)
				VALUES (?, 'oauth_token', 1, x'01', 1)`, shared)
			f.exec(t, `INSERT INTO oauth_pending(state, account_id, owner_user_id, flow, redirect_uri, expires_at)
				VALUES ('st-cid', ?, ?, 'web', 'https://c.example/oauth/return', 9999999999)`, shared, cid.UserID)
			stream, err := f.svc.Subscribe(t.Context(), tm.ana, 0, service.EventFilter{})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(stream.Close)
			// Past its first read of the journal, which would find what
			// follows without being told of it. A read still under way only
			// makes the test see less, never fail.
			time.Sleep(50 * time.Millisecond)

			if err := c.end(f, tm, cid); err != nil {
				t.Fatal(err)
			}

			want := account.StateChange{AccountID: shared, State: "error", Previous: "pending_auth", Reason: account.ReasonExpired}
			select {
			case ev, ok := <-stream.Events():
				var got account.StateChange
				if err := json.Unmarshal(ev.Payload, &got); !ok || err != nil || ev.Type != "account.state" || got != want {
					t.Errorf("Ana's stream heard %+v (%v, %v), want %+v", ev, ok, err, want)
				}
			case <-time.After(5 * time.Second):
				t.Error("Ana's stream heard nothing")
			}
			a, err := f.svc.GetAccount(t.Context(), tm.ana, shared)
			if err != nil || a.State != "error" || a.StateReason != account.ReasonExpired {
				t.Errorf("the mailbox Ana reads is %s, %q (%v)", a.State, a.StateReason, err)
			}
		})
	}
}
