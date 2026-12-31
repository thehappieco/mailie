package service

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"

	"github.com/thehappieco/mailie/internal/auth"
)

func TestEachCallerDoesOneThingAtATimeAndKeepsNobodyElseWaiting(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var searches turns
		done, err := searches.take(t.Context(), "ana")
		if err != nil {
			t.Fatal(err)
		}
		second := make(chan func(), 1)
		go func() {
			d, err := searches.take(t.Context(), "ana")
			if err != nil {
				t.Error(err)
			}
			second <- d
		}()
		leaving, leave := context.WithCancel(t.Context())
		left := make(chan error, 1)
		go func() {
			_, err := searches.take(leaving, "ana")
			left <- err
		}()
		synctest.Wait()
		if len(second) != 0 || len(left) != 0 {
			t.Fatal("a caller did two things at once")
		}
		other, err := searches.take(t.Context(), "rui")
		if err != nil {
			t.Fatal(err)
		}
		other()
		leave()
		if err := <-left; !errors.Is(err, context.Canceled) {
			t.Errorf("a caller who left while waiting got %v", err)
		}
		done()
		(<-second)()
		if len(searches.of) != 0 {
			t.Errorf("%d callers are remembered with nothing to do", len(searches.of))
		}
	})
}

func TestAPersonsSearchesAndTheirKeysAreOneCallers(t *testing.T) {
	key := func(prefix, by, workspace string) Principal {
		return Principal{Kind: auth.KindKey, KeyPrefix: prefix, CreatedBy: by, WorkspaceID: workspace}
	}
	for _, c := range []struct {
		who  string
		p    Principal
		want string
	}{
		{"a person signed in", Principal{Kind: auth.KindSession, UserID: "usr_ana", SessionID: "one"}, "usr_ana"},
		{"a key they made", key("k1", "usr_ana", "wsp_ana"), "usr_ana"},
		{"another", key("k2", "usr_ana", "wsp_team"), "usr_ana"},
		{"a key whose maker is gone", key("k3", "", "wsp_team"), "key:k3"},
		{"an operator's key", key("k4", "cli", "wsp_operator"), "key:k4"},
		{"another operator's key", key("k5", "cli", "wsp_operator"), "key:k5"},
	} {
		if got := searcher(c.p); got != c.want {
			t.Errorf("%s searches as %q, want %q", c.who, got, c.want)
		}
	}
}
