package config_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/thehappieco/mailie/internal/config"
)

// underAKeyService is an environment whose credentials AWS KMS seals, with a
// public origin for the web clients to redirect to, and extra over it.
func underAKeyService(t *testing.T, extra map[string]string) map[string]string {
	t.Helper()
	vars := map[string]string{
		"MAIL_ENV":                    "prod",
		"MAIL_CREDENTIAL_KMS_KEY_ARN": credentialKeyARN,
		"MAIL_DATA_DIR":               t.TempDir(),
		"MAIL_PUBLIC_URL":             "https://console.mailie.example",
	}
	for k, v := range extra {
		vars[k] = v
	}
	return vars
}

func TestLoadTakesASealedClientSecretOnlyUnderAKeyServiceAndNeverBesideAClearOne(t *testing.T) {
	const id, sealed, inClear = "web.example", "google-web.envelope", "GOCSPX-clear"
	for name, c := range map[string]struct {
		extra map[string]string
		// refuses is what Load says; empty takes it.
		refuses []string
	}{
		"sealed": {extra: map[string]string{
			"MAIL_GOOGLE_WEB_CLIENT_ID": id, "MAIL_GOOGLE_WEB_CLIENT_SECRET_SEALED": sealed,
		}},
		"in clear, under a key service too": {extra: map[string]string{
			"MAIL_GOOGLE_WEB_CLIENT_ID": id, "MAIL_GOOGLE_WEB_CLIENT_SECRET": inClear,
		}},
		"both": {
			extra: map[string]string{
				"MAIL_GOOGLE_WEB_CLIENT_ID": id, "MAIL_GOOGLE_WEB_CLIENT_SECRET": inClear,
				"MAIL_GOOGLE_WEB_CLIENT_SECRET_SEALED": sealed,
			},
			refuses: []string{"MAIL_GOOGLE_WEB_CLIENT_SECRET and MAIL_GOOGLE_WEB_CLIENT_SECRET_SEALED: set only one"},
		},
		"sealed, with no client": {
			extra:   map[string]string{"MAIL_GOOGLE_WEB_CLIENT_SECRET_SEALED": sealed},
			refuses: []string{"MAIL_GOOGLE_WEB_CLIENT_ID is unset"},
		},
		"a client with neither": {
			extra: map[string]string{"MAIL_GOOGLE_WEB_CLIENT_ID": id},
			refuses: []string{
				"MAIL_GOOGLE_WEB_CLIENT_ID needs MAIL_GOOGLE_WEB_CLIENT_SECRET or MAIL_GOOGLE_WEB_CLIENT_SECRET_SEALED",
			},
		},
		"sealed under a keyring": {
			extra: map[string]string{
				"MAIL_CREDENTIAL_KMS_KEY_ARN": "", "MAIL_CREDENTIAL_KEY_HEX": validKey,
				"MAIL_GOOGLE_WEB_CLIENT_ID": id, "MAIL_GOOGLE_WEB_CLIENT_SECRET_SEALED": sealed,
			},
			refuses: []string{"MAIL_GOOGLE_WEB_CLIENT_SECRET_SEALED: only where a key service seals the credentials"},
		},
		"sealed, on the way back from a key service": {
			extra: map[string]string{
				"MAIL_CREDENTIAL_KEY_HEX": validKey, "MAIL_CREDENTIAL_SEALER": "keyring",
				"MAIL_GOOGLE_WEB_CLIENT_ID": id, "MAIL_GOOGLE_WEB_CLIENT_SECRET_SEALED": sealed,
			},
			refuses: []string{"MAIL_GOOGLE_WEB_CLIENT_SECRET_SEALED: only where a key service seals the credentials"},
		},
		"each client by its own variables": {
			extra: map[string]string{
				"MAIL_GOOGLE_WEB_CLIENT_ID": id, "MAIL_GOOGLE_WEB_CLIENT_SECRET_SEALED": sealed,
				"MAIL_MICROSOFT_WEB_CLIENT_ID": id, "MAIL_MICROSOFT_WEB_CLIENT_SECRET": inClear,
				"MAIL_MICROSOFT_WEB_CLIENT_SECRET_SEALED": "microsoft-web.envelope",
			},
			refuses: []string{"MAIL_MICROSOFT_WEB_CLIENT_SECRET and MAIL_MICROSOFT_WEB_CLIENT_SECRET_SEALED: set only one"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			setenv(t, underAKeyService(t, c.extra))
			cfg, err := config.Load()
			if len(c.refuses) == 0 {
				if err != nil {
					t.Fatalf("Load: %v", err)
				}
				got := cfg.GoogleWeb
				if got.SecretSealed != c.extra["MAIL_GOOGLE_WEB_CLIENT_SECRET_SEALED"] ||
					got.ClientSecret != c.extra["MAIL_GOOGLE_WEB_CLIENT_SECRET"] || !got.Configured() {
					t.Fatalf("the Google web client: %+v", got)
				}
				return
			}
			if err == nil {
				t.Fatal("Load took it")
			}
			for _, want := range c.refuses {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("the refusal does not say %q:\n%v", want, err)
				}
			}
			if strings.Contains(err.Error(), inClear) {
				t.Errorf("the refusal repeats a secret:\n%v", err)
			}
		})
	}
}

func TestASealedClientSecretIsAFilesNameAndNothingElse(t *testing.T) {
	long := strings.Repeat("a", 128)
	for _, name := range []string{"google-web.envelope", "a", "A.b_c-9", long} {
		if !config.ValidCredentialName(name) {
			t.Errorf("%q is refused", name)
		}
	}
	// A path, a hidden file, and a client's secret pasted where its file's
	// name goes, which the refusal must not repeat.
	const pasted, microsofts = "GOCSPX-a_secret-pasted0123456", "abc8Q~a.secret-pasted_0123456"
	for _, name := range []string{"", ".", "..", ".hidden", "../up", "a/b", "/etc/passwd", "a b", "a\nb", "é", long + "a", pasted, microsofts} {
		if config.ValidCredentialName(name) {
			t.Errorf("%q is taken", name)
		}
	}
	for _, name := range []string{pasted, microsofts, "../up"} {
		setenv(t, underAKeyService(t, map[string]string{
			"MAIL_GOOGLE_WEB_CLIENT_ID": "web.example", "MAIL_GOOGLE_WEB_CLIENT_SECRET_SEALED": name,
		}))
		_, err := config.Load()
		if err == nil || !strings.Contains(err.Error(), "MAIL_GOOGLE_WEB_CLIENT_SECRET_SEALED: want the name of a file") {
			t.Fatalf("%q: %v", name, err)
		}
		if strings.Contains(err.Error(), name) {
			t.Errorf("the refusal repeats the value: %v", err)
		}
	}
}

func TestLoadNeverReadsASealedClientSecretsFile(t *testing.T) {
	// The command line, the backup and a one-off run load the daemon's
	// environment file with no credentials directory, or one they may not
	// read: the file is the daemon's to open, at its start.
	unreadable := filepath.Join(t.TempDir(), "credentials")
	if err := os.Mkdir(unreadable, 0o000); err != nil {
		t.Fatal(err)
	}
	for name, dir := range map[string]string{
		"no directory": "", "one that does not exist": filepath.Join(t.TempDir(), "none"), "one it may not read": unreadable,
	} {
		setenv(t, underAKeyService(t, map[string]string{
			"CREDENTIALS_DIRECTORY":     dir,
			"MAIL_GOOGLE_WEB_CLIENT_ID": "web.example", "MAIL_GOOGLE_WEB_CLIENT_SECRET_SEALED": "google-web.envelope",
		}))
		cfg, err := config.Load()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if cfg.CredentialsDir != dir || cfg.GoogleWeb.SecretSealed != "google-web.envelope" || cfg.GoogleWeb.ClientSecret != "" {
			t.Errorf("%s: directory %q, client %+v", name, cfg.CredentialsDir, cfg.GoogleWeb)
		}
	}
}

func TestTheConfigLineSaysAClientIsSealedAndNeverItsSecret(t *testing.T) {
	setenv(t, underAKeyService(t, map[string]string{
		"MAIL_GOOGLE_WEB_CLIENT_ID": "web.example", "MAIL_GOOGLE_WEB_CLIENT_SECRET_SEALED": "google-web.envelope",
		"MAIL_MICROSOFT_WEB_CLIENT_ID": "00000000-0000-0000-0000-000000000000", "MAIL_MICROSOFT_WEB_CLIENT_SECRET": "entra~clear",
	}))
	cfg, err := config.Load()
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	out := cfg.String()
	for _, want := range []string{"google_web=sealed", "microsoft_web=set"} {
		if !strings.Contains(out, want) {
			t.Errorf("String() does not say %q:\n%s", want, out)
		}
	}
	for _, never := range []string{"entra~clear", "google-web.envelope", "web.example"} {
		if strings.Contains(out, never) {
			t.Errorf("String() says %q:\n%s", never, out)
		}
	}

	setenv(t, underAKeyService(t, nil))
	if cfg, err = config.Load(); err != nil {
		t.Fatalf("Load: %v", err)
	}
	if out := cfg.String(); !strings.Contains(out, "google_web=unset") || !strings.Contains(out, "microsoft_web=unset") {
		t.Errorf("String() with no web client:\n%s", out)
	}
}
