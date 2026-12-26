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
