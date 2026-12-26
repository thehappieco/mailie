package config_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/thehappieco/mailie/internal/config"
)

// What a start refuses goes to standard error, and from there to a service
// manager's journal, again at every restart.
func TestARefusedSettingNeverRepeatsAKeyOrAPassword(t *testing.T) {
	key := strings.Repeat("0f", 32)
	for name, env := range map[string]map[string]string{
		"a previous key without its id":       {"MAIL_CREDENTIAL_PREVIOUS_KEYS": key},
		"a previous key before its id":        {"MAIL_CREDENTIAL_PREVIOUS_KEYS": key + ":1"},
		"a previous key after an equals sign": {"MAIL_CREDENTIAL_PREVIOUS_KEYS": "1=" + key},
		"a second previous key":               {"MAIL_CREDENTIAL_PREVIOUS_KEYS": "2:" + key + ", " + key},
		"a key in the id's place":             {"MAIL_CREDENTIAL_KEY_ID": key},
		"a password and no scheme":            {"MAIL_PUBLIC_URL": "ana:p$" + key + "@h.example.com"},
		"a password and one slash":            {"MAIL_PUBLIC_URL": "https:/ana:p$" + key + "@h.example.com"},
		"a password, and all of it":           {"MAIL_PUBLIC_URL": "https://ana:p$" + key + "@h.example.com"},
		"a password and a port out of range":  {"MAIL_PUBLIC_URL": "https://ana:p$" + key + "@h.example.com:99999"},
		"a password in an extra origin":       {"MAIL_CONNECT_SRC": "ana:p$" + key + "@h.example.com"},
	} {
		t.Run(name, func(t *testing.T) {
			vars := map[string]string{"MAIL_CREDENTIAL_KEY_HEX": validKey, "MAIL_DATA_DIR": t.TempDir()}
			for k, v := range env {
				vars[k] = v
			}
			setenv(t, vars)
			_, err := config.Load()
			if err == nil {
				t.Fatal("it was accepted")
			}
			if strings.Contains(err.Error(), key) {
				t.Errorf("the complaint repeats it: %v", err)
			}
			for k := range env {
				if !strings.Contains(err.Error(), k) {
					t.Errorf("the complaint does not name %s: %v", k, err)
				}
			}
		})
	}
}

func TestALineOfTheEnvironmentFileThatIsNoAssignmentIsNeverRepeated(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".env")
	if err := os.WriteFile(path, []byte("# keys\nMAIL_CREDENTIAL_KEY_HEX: LEAKED\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := config.LoadDotEnv(path)
	if err == nil || strings.Contains(err.Error(), "LEAKED") || !strings.Contains(err.Error(), "line 2") {
		t.Errorf("want the line's number and none of its text, got %v", err)
	}
}
