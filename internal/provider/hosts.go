package provider

import "strings"

// ownHosts are the names of each provider's own mail servers, IMAP and
// submission: the ones a mailbox is given when nobody names any. An older name
// of the provider's, or one of a separate cloud of its, is not here: whether
// it takes what this server's client is granted was never seen.
var ownHosts = map[Kind][]string{
	KindGmail:     {"imap.gmail.com", "smtp.gmail.com"},
	KindMicrosoft: {"outlook.office365.com", "smtp.office365.com"},
}

// OwnHost reports whether host is one of the provider's own mail servers. It
// is what decides where an access token may be sent, so it knows whole names
// and nothing else: no domain, no address, and none for a provider that signs
// in with a password.
func OwnHost(kind Kind, host string) bool {
	for _, own := range ownHosts[kind] {
		if strings.EqualFold(own, host) {
			return true
		}
	}
	return false
}
