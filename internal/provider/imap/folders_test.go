package imap

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/thehappieco/mailie/internal/provider"
)

func TestOneFolderNobodyCanReadTheNameOfDoesNotHideTheOthers(t *testing.T) {
	// A server that names folders as people wrote them, which Dovecot does once it
	// was told that this client reads UTF-8, says "R&D" as it is.
	names := []struct {
		said, want string // want is empty where it is left out
	}{
		{`"R&D"`, ""}, {`"a&b & c"`, ""}, {"caf\xe9", ""}, {`"Entw&APw-rfe"`, "Entwürfe"}, {`"caixa & CIA"`, ""},
		{`"P&- e &-"`, "P& e &"}, {`"&"`, ""}, {`"&A-"`, ""}, {`"&AGE-"`, ""}, {`"&2D0-"`, ""}, {`"&2D3eAA-"`, "\U0001F600"},
		{`"&AOk-&AOk-"`, ""}, {`"&AOk-&-"`, "é&"}, {`"&AOkA6Q-,"`, "éé,"}, {`"&AOk=-"`, ""}, {`"a\"b\\&-"`, `a"b\&`},
		{"{4}\r\n&\xc3\xa9-", ""}, {"Pasta", "Pasta"}, {`"Relat` + "\u00c3\u0089" + `rios"`, "Relat\u00c3\u0089rios"},
		{`"two&AAoADQ-lines"`, "two\n\rlines"},
	}
	var said strings.Builder
	var want []string
	for i, n := range names {
		fmt.Fprintf(&said, "* LIST () \"/\" %s\r\n* STATUS %s (MESSAGES %d UIDNEXT 9)\r\n", n.said, n.said, i)
		if n.want != "" {
			want = append(want, n.want)
		}
		if _, err, _ := readThrough(1, "* LIST () \"/\" "+n.said+"\r\n<tag> OK done\r\n", false); (err == nil) != (n.want != "") {
			t.Errorf("go-imap reads %s by itself with %v", n.said, err)
		}
	}
	sess := hostileWith("LIST-STATUS", says(0, "LIST", said.String())).open(t, provider.RoleSync)
	folders, err := sess.ListFolders(t.Context(), true)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, f := range folders {
		got = append(got, f.Name)
		if f.Status == nil || f.Status.UIDNext != 9 {
			t.Errorf("%q has no figures: %+v", f.Name, f)
		}
	}
	if !slices.Equal(got, want) {
		t.Errorf("the folders are\n%q, want\n%q", got, want)
	}
	if n := sess.wire.leftOut(); n != len(names)-len(want) {
		t.Errorf("%d were left out, want %d", n, len(names)-len(want))
	}
	if _, err := sess.Select(t.Context(), "Pasta", true, 0); err != nil {
		t.Errorf("the connection was not left as it was: %v", err)
	}
}
