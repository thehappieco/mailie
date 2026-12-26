package obs_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/thehappieco/mailie/internal/obs"
)

func TestAnAddressKeepsOnlyItsFirstLetterAndDomain(t *testing.T) {
	got := obs.Redact("fetching for alice.smith+work@example.com now")
	if strings.Contains(got, "alice.smith") {
		t.Fatalf("the local part survived: %q", got)
	}
	if !strings.Contains(got, "a…@example.com") {
		t.Fatalf("want a…@example.com, got %q", got)
	}
}

func TestAnAddressInAnyScriptKeepsOnlyItsFirstLetterToo(t *testing.T) {
	for in, want := range map[string]string{
		"refused joão@exemplo.com.br":   "refused j…@exemplo.com.br",
		"refused müller@beispiel.de":    "refused m…@beispiel.de",
		"refused o'brien@example.ie":    "refused o…@example.ie",
		"refused josé@correo.españa.es": "refused j…@correo.españa.es",
	} {
		if got := obs.Redact(in); got != want {
			t.Errorf("Redact(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestAnAddressIsMaskedInEveryShapeAServerPrints(t *testing.T) {
	for _, tc := range []struct{ name, in, want string }{
		{"a quoted local part", `550 <"ana lima"@example.com> unknown`, `550 <a…@example.com> unknown`},
		{"a quoted local part that starts a line", `"ana lima"@example.com: no such user`, `a…@example.com: no such user`},
		{"a quoted local part with a quote in it", `to "ana \"li\" ma"@example.com`, `to a…@example.com`},
		{"a quoted local part an error quotes again", `for \"ana lima\"@example.com`, `for a…@example.com`},
		{"a quoted local part that starts with no letter", `to " ana"@example.com`, `to …@example.com`},
		{"a quoted address before a domain", `to "ana@example.com"@relay.example.net`, `to a…@relay.example.net`},
		{"two quoted ones", `"ana lima"@example.com, "bea sá"@example.org`, `a…@example.com, b…@example.org`},
		{"a local part of another script", "refused анна.иванова@пример.рф", "refused а…@пример.рф"},
		{"one with an accent of its own", "refused jose\u0301.lima@example.com", "refused j…@example.com"},
		{"one with a picture in it", "refused ana\U0001F469\U0001F3FD\u200D\U0001F4BBlima@example.com", "refused a…@example.com"},
		{"a domain in its ASCII form", "refused ana.lima@xn--e1afmkfd.xn--p1ai", "refused a…@xn--e1afmkfd.xn--p1ai"},
		{"an escaped @", "GET /principals/ana.lima%40example.com/ 404", "GET /principals/a…%40example.com/ 404"},
		{"an escaped @ in a web address", "at https://dav.example.com/u/ana.lima%40example.com/in", "at https://dav.example.com/u/a…%40example.com/in"},
		{"an @ escaped twice", "login ana.lima%2540example.com", "login a…%2540example.com"},
		{"escaped letters before it", "login jo%C3%A3o.lima%40example.com", "login j…%40example.com"},
		{"a guest of a Microsoft tenant", "account 'ana.lima_example.com#EXT#@contoso.onmicrosoft.com' is", "account 'a…@contoso.onmicrosoft.com' is"},
		{"a mark at the end of a local part", "refused ana.lima!@example.com", "refused a…@example.com"},
		{"a mask of the server's own", "sent to an***ma@example.com and ana.l••••@example.com", "sent to a…@example.com and a…@example.com"},
		{"a mask in brackets", "sent to ana.l[...]@example.com", "sent to a…@example.com"},
		{"an @ in brackets", "write to ana.lima[at]example.com or ana.lima (at) example.com", "write to a…[at]example.com or a… (at) example.com"},
		{"an address of a host's number", "ana.lima@[192.0.2.1] and ana.lima@[IPv6:2001:db8::1]", "a…@[192.0.2.1] and a…@[IPv6:2001:db8::1]"},
	} {
		got := obs.Redact(tc.in)
		if got != tc.want {
			t.Errorf("%s: Redact(%q)\n got %q\nwant %q", tc.name, tc.in, got, tc.want)
		}
		if again := obs.Redact(got); again != got {
			t.Errorf("%s: not stable: %q became %q", tc.name, got, again)
		}
	}
}

func TestAnOrdinaryLineStaysAsItIs(t *testing.T) {
	for _, line := range []string{
		// Versions and module paths.
		"built with a@v1.2.3",
		"github.com/emersion/go-imap/v2@v2.0.0-beta.7 and golang.org/x/net@v0.47.0",
		"modernc.org/sqlite@v1.40.1/lib/sqlite.go:123 +0x1c",
		"example.com/mod@v0.0.0-20261226134200-9f3c0a7be41d",
		`"vue@^3.5.0", "@types/node@24.1.0", typescript@5.9.2(vue@3.5.0)`,
		"image alpine@sha256:9f3c0a7be41d2c58",
		// Ids, selectors, digests and names.
		"account acc_9f3c0a7be41d2c58 workspace wsp_operator user usr_0011223344556677",
		"workspace 0b4a3c5e-0000-4000-8000-000000000001 selector tst_9f3c0a7be41d2c58",
		"sha256 " + strings.Repeat("0f", 32),
		"backup db/2026/12/26/mailie-20261226T134200Z-9f3c0a7be41d2c58.mlbk written",
		"backup_mailie-2026-12-26-134200-9f3c0a7be41d2c58-9f3c0a7be41d2c58.db",
		"mailserver_http_request_seconds_bucket and sync_passes_total_by_account_folder_and_outcome",
		"index messages_account_folder_internal_date dropped, usage_messages_update_of_vanished_at kept",
		// Times, addresses of hosts and numbers.
		"2026-12-26T13:42:00.123456789Z took 1.5s, next at 13:45:00+01:00",
		"listening on 127.0.0.1:8080 and [::1]:8080",
		"92% done, 40% left, 100%4 of it",
		// What a mail server says with no address in it.
		`* OK [UIDVALIDITY 3857529045] UIDs valid @ 4392`,
		`BAD "INBOX/a b" @ line 3`,
		"dial tcp: lookup imap.example.com on 10.0.0.2:53: no such host",
		"look at example.com, or (at) once, and at [at] most",
		// Quotes that hold no address.
		`origin "a", suffix "@example.com"`,
		`{"kind":"suffix","value":"@example.com"}`,
	} {
		if got := obs.Redact(line); got != line {
			t.Errorf("Redact(%q)\n got %q", line, got)
		}
	}
}

func TestAnAPIKeyKeepsItsPrefixAndLosesItsSecret(t *testing.T) {
	// The prefix is a lookup selector, so keeping it makes a log line
	// traceable to a caller; the rest authenticates and must not survive.
	got := obs.Redact("key deadbeef.Zm9vYmFyYmF6cXV4Zm9vYmFyYmF6cXV4Zm9vYmFyYmF6 rejected")
	if strings.Contains(got, "Zm9vYmFy") {
		t.Fatalf("the secret survived: %q", got)
	}
	if !strings.Contains(got, "deadbeef.") {
		t.Fatalf("the prefix should survive for correlation: %q", got)
	}
}

func TestTheLogNeverHoldsAnIssuedCredential(t *testing.T) {
	// A key an issuer makes: a short word, a selector of 16 hex, a dot and
	// 43 characters of secret. The selector stays, as an own key's prefix
	// does; the secret never reaches a line, as a message, an attribute or
	// an error.
	const selector, secret = "tst_9f3c0a7be41d2c58", "AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8"
	for _, in := range []string{
		"refused " + selector + "." + secret + " at once",
		"(" + selector + "." + secret + ")",
		selector + "." + secret,
	} {
		got := obs.Redact(in)
		if strings.Contains(got, secret[:12]) || !strings.Contains(got, selector+".[redacted]") {
			t.Errorf("Redact(%q) = %q", in, got)
		}
	}
	for _, format := range []string{"json", "text"} {
		var buf bytes.Buffer
		lg := obs.NewLoggerTo(&buf, "info", format)
		lg.Warn("a credential "+selector+"."+secret, "presented", selector+"."+secret,
			"err", fmt.Errorf("checking %s.%s: refused", selector, secret))
		if out := buf.String(); strings.Contains(out, secret[:12]) || !strings.Contains(out, selector) {
			t.Errorf("%s: %s", format, out)
		}
	}
}

func TestTheLogNeverHoldsASecretBehindAPrefixOfTwoWords(t *testing.T) {
	// A credential that names itself: two short words, each with its
	// underscore, and 32 bytes in base64url, whatever letters they are.
	const prefix = "tst_kind_"
	for _, secret := range []string{
		"AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8",
		"ab_cd-efZGVhZGJlZWZkZWFkYmVlZmRlYWRiZWVmZGU",
		strings.Repeat("a", 43),
		strings.Repeat("_", 43),
	} {
		for in, want := range map[string]string{
			prefix + secret: prefix + "[redacted]",
			"refused " + prefix + secret + " at once": "refused " + prefix + "[redacted] at once",
			`{"ticket":"` + prefix + secret + `"}`:    `{"ticket":"` + prefix + `[redacted]"}`,
			"/v1/links/" + prefix + secret + "/open":  "/v1/links/" + prefix + "[redacted]/open",
			// Nothing glued to it says where it ends.
			prefix + secret + "-x": prefix + "[redacted]",
		} {
			got := obs.Redact(in)
			if got != want {
				t.Errorf("Redact(%q) = %q, want %q", in, got, want)
			}
			if again := obs.Redact(got); again != got {
				t.Errorf("not stable: %q became %q", got, again)
			}
		}
		for _, format := range []string{"json", "text"} {
			var buf bytes.Buffer
			obs.NewLoggerTo(&buf, "info", format).Warn("a credential "+prefix+secret, "presented", prefix+secret,
				"err", fmt.Errorf("checking %s%s: refused", prefix, secret))
			if out := buf.String(); strings.Contains(out, secret) || strings.Count(out, prefix+"[redacted]") != 3 {
				t.Errorf("%s: %s", format, out)
			}
		}
	}
}

func TestAnAuthorizationHeaderNeverSurvives(t *testing.T) {
	got := obs.Redact("Authorization: Bearer ya29.a0AfH6SMBx-very-long-google-token")
	if strings.Contains(got, "ya29") {
		t.Fatalf("the bearer token survived: %q", got)
	}
}

func TestTheXOAUTH2LineNeverSurvives(t *testing.T) {
	// The IMAP wire trace prints this verbatim, and the base64 blob is a
	// live access token.
	got := obs.Redact("C: a3 AUTHENTICATE XOAUTH2 dXNlcj1tZUBleGFtcGxlLmNvbQFhdXRoPUJlYXJlciB0b2sxMjMBAQ==")
	if strings.Contains(got, "dXNlcj1t") {
		t.Fatalf("the SASL initial response survived: %q", got)
	}
	if !strings.Contains(got, "AUTHENTICATE XOAUTH2") {
		t.Fatalf("the command itself should stay legible: %q", got)
	}
}

func TestAnAttributeNamedLikeACredentialIsDroppedWhole(t *testing.T) {
	var buf bytes.Buffer
	lg := obs.NewLoggerTo(&buf, "debug", "text")
	lg.Info("refreshed", "refresh_token", "1//0eXaMpLe-refresh-token", "account", "acc_1")

	if strings.Contains(buf.String(), "0eXaMpLe") {
		t.Fatalf("a token attribute reached the log: %s", buf.String())
	}
}

func TestATicketNeverReachesTheLogWhateverItLooksLike(t *testing.T) {
	// One for a single use has no shape of its own in this server: only its
	// name says what it is, on a line, on a logger or in a group, and as an
	// error or bytes too.
	const ticket = "LEAKED"
	for _, format := range []string{"json", "text"} {
		var buf bytes.Buffer
		lg := obs.NewLoggerTo(&buf, "debug", format)
		lg.Info("line", "ticket", ticket, "account", "acc_1")
		lg.Warn("line", "enrol_ticket", ticket, "Ticket", errors.New(ticket), "tickets", []string{ticket})
		lg.With("ticket", ticket).Error("line")
		lg.WithGroup("ticket").Info("line", "value", ticket)
		lg.Info("line", slog.Group("request", "ticket", ticket, "seq", 7))
		out := buf.String()
		if strings.Contains(out, ticket) || strings.Count(out, "[redacted]") != 7 {
			t.Errorf("%s: a ticket reached the log, or one was not masked:\n%s", format, out)
		}
		if !strings.Contains(out, "acc_1") || !strings.Contains(out, `seq":7`) && !strings.Contains(out, "seq=7") {
			t.Errorf("%s: what stands beside a ticket went with it:\n%s", format, out)
		}
	}
}

// errFromProvider is what a provider's refusal looks like on the way to a log
// line: an error value, not a string, quoting the account it refused.
var errFromProvider = errors.New("oauth: invalid_grant: AADSTS50020: User account 'alice.smith@contoso.com' " +
	"does not exist in tenant; retried with Authorization: Bearer ya29.a0AfH6SMBx-live-access-token")

func TestTheProcessLoggerMasksAddressesAtEveryLevel(t *testing.T) {
	for _, format := range []string{"json", "text"} {
		for _, level := range []string{"debug", "info", "warn", "error"} {
			var buf bytes.Buffer
			lg := obs.NewLoggerTo(&buf, level, format)
			lg.Log(context.Background(), levelOf(t, level), "signing in bob@contoso.onmicrosoft.com",
				"login", "carol.jones@example.org")

			out := buf.String()
			for _, leaked := range []string{"bob@", "carol.jones"} {
				if strings.Contains(out, leaked) {
					t.Errorf("%s/%s: %q reached the log: %s", format, level, leaked, out)
				}
			}
			if !strings.Contains(out, "b…@contoso.onmicrosoft.com") || !strings.Contains(out, "c…@example.org") {
				t.Errorf("%s/%s: the masked forms are missing: %s", format, level, out)
			}
		}
	}
}

func TestAnAddressOrATokenInsideAnErrorIsMaskedToo(t *testing.T) {
	// The attribute every failure is logged under is "err", and slog hands
	// an error to the handler as a value, not as a string.
	for _, format := range []string{"json", "text"} {
		var buf bytes.Buffer
		lg := obs.NewLoggerTo(&buf, "info", format)
		lg.Warn("authorization failed", "account", "acc_1", "err", fmt.Errorf("finishing consent: %w", errFromProvider))

		out := buf.String()
		for _, leaked := range []string{"alice.smith", "ya29", "live-access-token"} {
			if strings.Contains(out, leaked) {
				t.Errorf("%s: %q reached the log: %s", format, leaked, out)
			}
		}
		if !strings.Contains(out, "a…@contoso.com") || !strings.Contains(out, "AADSTS50020") {
			t.Errorf("%s: the error should stay legible, masked: %s", format, out)
		}
	}
}

func TestAnyOtherValueIsMaskedTooAndANilErrorIsHarmless(t *testing.T) {
	var buf bytes.Buffer
	lg := obs.NewLoggerTo(&buf, "info", "json")
	var missing *os.PathError
	lg.Info("values", "hosts", []string{"dave@example.net"}, "cause", error(missing), "none", nil)

	out := buf.String()
	if strings.Contains(out, "dave@") {
		t.Errorf("an address inside a slice reached the log: %s", out)
	}
	if !strings.Contains(out, `"none":"<nil>"`) {
		t.Errorf("a nil value should log as <nil>: %s", out)
	}
}

// An error of net/http or net/url quotes the whole address it was given, and an
// address has two places for a credential.
func TestAWebAddressLosesItsPasswordAndItsQuery(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"https://id.example.com/oauth/token", "https://id.example.com/oauth/token"},
		{"listening on http://127.0.0.1:8080, ready", "listening on http://127.0.0.1:8080, ready"},
		{"http://[::1]:8080/v1", "http://[::1]:8080/v1"},
		{"see https://example.com/help (now)", "see https://example.com/help (now)"},
		{`Get "https://h.example.com/p?token=LEAK&x=LEAK": EOF`, `Get "https://h.example.com/p?[redacted]": EOF`},
		{"https://h.example.com/return#access=LEAK", "https://h.example.com/return#[redacted]"},
		{"https://h.example.com?LEAK", "https://h.example.com?[redacted]"},
		{"postgres://user:LEAK@db.example.com:5432/mail", "postgres://[redacted]@db.example.com:5432/mail"},
		{"https://LEAK@h.example.com/p", "https://[redacted]@h.example.com/p"},
		{`parse "postgres://user:LEAK@h:bad/db": invalid port`, `parse "postgres://[redacted]": invalid port`},
		// What net/url really says of such an address repeats a piece of it.
		{
			`parse "https://ana:LEAK/2@h.example.com": invalid port ":LEAK" after host`,
			`parse "https://[redacted]": invalid port [redacted] after host`,
		},
		{`parse "https://ana:LE%zzAK@h/db": invalid URL escape "%zz"`, `parse "https://[redacted]@h/db": invalid URL escape [redacted]`},
		// Passwords nobody escaped: each character that ends a part of an
		// address, and a space, which ends the address itself.
		{"postgres://user:LE/AK@h/db", "postgres://[redacted]"},
		{"postgres://user:LE?AK@h/db", "postgres://[redacted]"},
		{"postgres://user:LE#AK@h/db", "postgres://[redacted]"},
		{"postgres://user:12/LEAK@h/db", "postgres://[redacted]"},
		{"postgres://user:LEAK@LE/AK@h/db", "postgres://[redacted]"},
		{"postgres://user:LEAK@AK@h/db", "postgres://[redacted]@h/db"},
		{`parse "postgres://user:LE AK@h/db": bad`, `parse "postgres://[redacted]@h/db": bad`},
		{`parse "postgres://user:LE\"AK@h/db": bad`, `parse "postgres://[redacted]@h/db": bad`},
		{`{\"u\":\"https://h.example.com/p?t=LEAK\"}`, `{\"u\":\"https://h.example.com/p?[redacted]\"}`},
		// No scheme, or no address at all.
		{"GET /oauth/return?code=LEAK&state=LEAK&page=2", "GET /oauth/return?code=[redacted]&state=[redacted]&page=2"},
		{"body refresh_token=LEAK&client_id=abc", "body refresh_token=[redacted]&client_id=abc"},
		// A header's value, two words, where one was expected.
		{"access_token=Bearer LEAK", "access_token=[redacted]"},
		{"password=Basic LEAK", "password=[redacted]"},
		{"GET /p?key=bearer LEAK", "GET /p?key=[redacted]"},
		// The header rule takes the scheme: it must find the password gone.
		{"basic https://ana:LEAK@h/p", "basic [redacted]://[redacted]@h/p"},
		{
			`helper said {"AccessKeyId":"LEAK","SecretAccessKey": "LEAK","Version":1}`,
			`helper said {"AccessKeyId":"[redacted]","SecretAccessKey": "[redacted]","Version":1}`,
		},
		// The daemon's own start line, with two origins that have a port.
		{"connect_src=http://a.localhost:8290 http://b.localhost:8290", "connect_src=http://a.localhost:8290 http://b.localhost:8290"},
	} {
		got := obs.Redact(tc.in)
		if got != tc.want {
			t.Errorf("Redact(%q)\n got %q\nwant %q", tc.in, got, tc.want)
		}
		if again := obs.Redact(got); again != got {
			t.Errorf("Redact is not stable: %q became %q", got, again)
		}
	}
}

// The three ways an address reaches slog: inside an error, as a value of its
// own, and in the message, which is where net/http's own log puts it.
func TestTheLogNeverHoldsAnAddressesCredentials(t *testing.T) {
	const address = "https://user:LEAKED@h.example.com/p?token=LEAKED"
	u, err := url.Parse(address)
	if err != nil {
		t.Fatal(err)
	}
	cause := fmt.Errorf("asking: %w", &url.Error{Op: "Get", URL: address, Err: errors.New("no route to host")})
	for _, format := range []string{"json", "text"} {
		var buf bytes.Buffer
		lg := obs.NewLoggerTo(&buf, "debug", format)
		lg.Error("it failed", "err", cause)
		lg.Error("it failed", "at", u)
		lg.Error("it failed: " + cause.Error())
		lg.WithGroup("call").Error("it failed", slog.Group("to", "err", errors.Join(cause)))
		slog.NewLogLogger(lg.Handler(), slog.LevelWarn).Printf("http: %v", cause)

		out := buf.String()
		if strings.Contains(out, "LEAKED") {
			t.Errorf("%s: a credential of an address reached the log: %s", format, out)
		}
		if n := strings.Count(out, "h.example.com/p"); n != 5 {
			t.Errorf("%s: %d of 5 lines still say where: %s", format, n, out)
		}
	}
}

func TestAKeyAnErrorQuotesNeverSurvivesAndADigestDoes(t *testing.T) {
	key := strings.Repeat("0f", 32)
	if got := obs.Redact(`MAIL_X: "` + key + `" is not one`); got != `MAIL_X: "[redacted]" is not one` {
		t.Errorf("a quoted key: %s", got)
	}
	var buf bytes.Buffer
	obs.NewLoggerTo(&buf, "info", "json").Info("uploaded", "sha256", key)
	if !strings.Contains(buf.String(), key) {
		t.Errorf("a digest is gone from its line: %s", buf.String())
	}
}

func TestAGroupNamedLikeACredentialLosesEveryMember(t *testing.T) {
	var buf bytes.Buffer
	lg := obs.NewLoggerTo(&buf, "info", "json")
	lg.Info("m", slog.Group("credentials", "user", "LEAKED", "n", 7))
	lg.WithGroup("token").Info("m", "value", "LEAKED")
	if out := buf.String(); strings.Contains(out, "LEAKED") || strings.Contains(out, `"n":7`) {
		t.Errorf("a member of a credential's group reached the log: %s", out)
	}
}

func levelOf(t *testing.T, name string) slog.Level {
	t.Helper()
	var l slog.Level
	if err := l.UnmarshalText([]byte(name)); err != nil {
		t.Fatal(err)
	}
	return l
}

func TestLoggerFromNeverReturnsNil(t *testing.T) {
	if obs.LoggerFrom(context.Background()) == nil {
		t.Fatal("a handler that must nil-check before logging is a handler that stops logging")
	}
	lg := obs.NewLogger("info", "text")
	if got := obs.LoggerFrom(obs.WithLogger(context.Background(), lg)); got != lg {
		t.Fatal("WithLogger/LoggerFrom did not round-trip")
	}
}

func TestMetricsRegisterOnAnIsolatedRegistry(t *testing.T) {
	m := obs.NewMetrics()
	m.SyncPasses.WithLabelValues("acc_1", "INBOX", "ok").Inc()

	families, err := m.Registry().Gather()
	if err != nil {
		t.Fatalf("Gather: %v", err)
	}
	for _, f := range families {
		if f.GetName() == "mailserver_sync_passes_total" {
			return
		}
	}
	t.Fatal("mailserver_sync_passes_total was not registered")
}
