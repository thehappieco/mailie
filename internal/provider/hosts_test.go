package provider_test

import (
	"testing"

	"github.com/thehappieco/mailie/internal/provider"
)

func TestOnlyAProvidersOwnNamesAreItsServers(t *testing.T) {
	for _, c := range []struct {
		kind provider.Kind
		host string
		want bool
	}{
		{provider.KindGmail, "imap.gmail.com", true},
		{provider.KindGmail, "SMTP.Gmail.com", true},
		{provider.KindMicrosoft, "outlook.office365.com", true},
		{provider.KindMicrosoft, "smtp.office365.com", true},

		{provider.KindGmail, "imap.googlemail.com", false},
		{provider.KindMicrosoft, "smtp-mail.outlook.com", false},
		{provider.KindMicrosoft, "outlook.office365.us", false},
		{provider.KindGmail, "outlook.office365.com", false},
		{provider.KindMicrosoft, "imap.gmail.com", false},
		{provider.KindGmail, "imap.gmail.com.mail.example", false},
		{provider.KindGmail, "ximap.gmail.com", false},
		{provider.KindGmail, "gmail.com", false},
		{provider.KindGmail, "imap.gmail.com:993", false},
		{provider.KindGmail, " imap.gmail.com", false},
		{provider.KindGmail, "ımap.gmail.com", false},
		{provider.KindGmail, "", false},
		{provider.KindIMAP, "imap.gmail.com", false},
		{provider.KindIMAP, "", false},
	} {
		if got := provider.OwnHost(c.kind, c.host); got != c.want {
			t.Errorf("%s at %q: %t, want %t", c.kind, c.host, got, c.want)
		}
	}
}

func TestEveryProviderAGrantComesFromHasServersOfItsOwn(t *testing.T) {
	// What a mailbox is given when nobody names servers is what its grant may
	// be sent to, or none could ever connect.
	for kind, hosts := range map[provider.Kind][]string{
		provider.KindGmail:     {"imap.gmail.com", "smtp.gmail.com"},
		provider.KindMicrosoft: {"outlook.office365.com", "smtp.office365.com"},
	} {
		for _, host := range hosts {
			if !provider.OwnHost(kind, host) {
				t.Errorf("%s does not own %s", kind, host)
			}
		}
	}
}
