package obs

import (
	"bytes"
	"strings"
	"testing"
)

func TestAPanicIsLoggedByItsTypeAndStackAndNeverItsText(t *testing.T) {
	var out bytes.Buffer
	log := NewLoggerTo(&out, "info", "text")
	func() {
		defer func() {
			if p := recover(); p != nil {
				Panicked(log, "a connection panicked", p, "account", "acc_1")
			}
		}()
		panic("the words of a server")
	}()
	said := out.String()
	for _, want := range []string{"level=ERROR", "a connection panicked", "account=acc_1", "panic_type=string",
		"TestAPanicIsLoggedByItsTypeAndStackAndNeverItsText"} {
		if !strings.Contains(said, want) {
			t.Errorf("the log lacks %q: %s", want, said)
		}
	}
	if strings.Contains(said, "the words of a server") {
		t.Errorf("the log repeats the panic's text: %s", said)
	}
}
