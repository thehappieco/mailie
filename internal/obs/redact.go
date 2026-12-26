package obs

import (
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strings"
)

// Redaction of identifiers and credentials in log output.
//
// This server holds, for several people at once, the address of everyone they
// correspond with and a refresh token that opens their mailbox. A log line is
// the easiest way for either to leave the machine: aggregators have their own
// retention, their own access rules and none of this database's encryption.
//
// So three defences, applied to every record at every level:
//
//  1. By shape. Anything that looks like an email address keeps its first
//     letter and its domain, which is enough to match a line to a row for
//     somebody who already has the database and not enough to name anyone for
//     somebody who has only the logs. An API key keeps its prefix — the prefix
//     is a lookup selector, not a secret, and it is what makes a line
//     traceable to a caller — and loses the part that authenticates.
//
//  2. By key. An attribute whose name says it carries a credential is dropped
//     whole, because an access token has no shape to recognise: it is
//     whatever the provider decided to mint. So is everything inside a group
//     named that way.
//
//  3. By place. A web address keeps its scheme, host and path, and loses the
//     two places where a credential travels in one: what comes before the @,
//     and everything after the ?. The commonest way in is an error of
//     net/http or net/url, which quotes the whole address it was given.
//
// Message bodies and subjects are not redacted here because they are not
// logged at all; see the project rules.

// domainRE is the domain of an address: labels of any script, the last one
// of letters alone, which a version such as "a@v1.2.3" does not have.
const domainRE = `[\p{L}\p{M}\p{N}.-]+\.[\p{L}\p{M}]{2,}`

var (
	// emailRE is an address with a real domain. The prefix keeps one
	// character so two different senders do not collapse into one line.
	// Letters are any script's: with ASCII classes, "joão@exemplo.com.br"
	// matched only from the "o" before the @, and "joão" reached the log
	// whole — and net/mail, which checks every address here, accepts it.
	//
	// What stands between that letter and the @ is what servers print there:
	// the marks a local part may hold ("ana_example.org#EXT#@", how Microsoft
	// names a guest) and a mask of the server's own ("an***@", "an[...]@").
	// The @ may be escaped as a web address has it (%40), or written in
	// brackets ("[at]"), and an IP address in brackets stands for a domain.
	// Left out: "/", "=", "&" and "?", which a local part may hold and a line
	// far more often puts before an address, and a host with no dot, which is
	// what an "a@b" of any other kind looks like.
	emailRE = regexp.MustCompile(`([\p{L}\p{N}])[\p{L}\p{M}\p{N}\p{So}\p{Sk}\x{200D}._%+'!#$*^~•…-]*` +
		`(?:[\[({<][^\s@]{0,64}[\])}>])?` +
		`((?:@|%(?:25)?40| ?[\[(](?i:at)[\])] ?)` + domainRE + `|@\[(?:IPv6:)?[0-9A-Fa-f:.]+\])`)
	// quotedEmailRE is one whose local part is quoted, as it must be when it
	// holds a space. The quote opens it only where a value starts, so that
	// what ends another quote is not taken for the start of one.
	quotedEmailRE = regexp.MustCompile(`(^|[\s<(\[:=,;'])\\*"([\p{L}\p{N}]?)(?:[^"\\\r\n]|\\.){0,64}\\*"(@` + domainRE + `)`)
	// apiKeyRE is this project's key format: an 8-hex lookup prefix, a dot,
	// and 32 random bytes in base64url.
	apiKeyRE = regexp.MustCompile(`\b([0-9a-f]{8})\.[A-Za-z0-9_-]{20,}`)
	// issuedKeyRE is the shape of a key an issuer makes elsewhere and this
	// server mirrors: a short word and an underscore, a selector of 16 hex
	// characters, a dot, and 32 random bytes in base64url. apiKeyRE never
	// matches it (no word boundary before the selector's last 8 hex). The
	// selector stays, as an own key's prefix does.
	issuedKeyRE = regexp.MustCompile(`\b([a-z]{2,8}_[0-9a-f]{16})\.[A-Za-z0-9_-]{43}`)
	// prefixedSecretRE is a credential that says what it is in a lower-case
	// prefix of two short words, each with its underscore, before 32 random
	// bytes in base64url. The prefix stays; nothing after it names anything.
	prefixedSecretRE = regexp.MustCompile(`\b((?:[a-z]{2,8}_){2})[A-Za-z0-9_-]{43,}`)
	// bearerRE catches a credential that arrived as a header value.
	bearerRE = regexp.MustCompile(`(?i)\b(bearer|basic)\s+[A-Za-z0-9._~+/=-]+`)
	// xoauth2RE catches the SASL initial response, which is a base64 blob
	// containing "auth=Bearer <token>".
	xoauth2RE = regexp.MustCompile(`(?i)\b(AUTHENTICATE|AUTH)\s+(XOAUTH2|OAUTHBEARER|PLAIN|LOGIN)\s+\S+`)
	// quotedURLRE is an address a Go error quotes. Inside the quotes it may
	// hold anything, a space in a password included, up to the closing one.
	quotedURLRE = regexp.MustCompile(`"([A-Za-z][A-Za-z0-9+.-]*://)((?:[^"\\]|\\.)*)"`)
	// urlRE is any other address, up to what cannot be in one.
	urlRE = regexp.MustCompile(`([A-Za-z][A-Za-z0-9+.-]*://)([^\s"'<>]+)`)
	// paramRE is a parameter that carries a credential in an address with no
	// scheme, a path alone. A header's value written as one is two words.
	paramRE = regexp.MustCompile(`(?i)([?&][a-z_-]*(?:key|code|state)=)(?:(?:bearer|basic)\s+)?[^&\s"'<>]+`)
	// formRE is a value named as a credential in a form, wherever it starts.
	formRE = regexp.MustCompile(`(?i)((?:token|secret|password|passwd|passphrase|verifier|assertion)=)(?:(?:bearer|basic)\s+)?[^&\s"'<>]+`)
	// jsonRE is the same in a JSON document, as the AWS SDK quotes what a
	// credential helper printed.
	jsonRE = regexp.MustCompile(`(?i)("[a-z_]*(?:token|secret|password|accesskey)[a-z_]*"\s*:\s*")[^"]*`)
	// invalidPartRE is what net/url says of an address it could not read: a
	// piece of it, quoted on its own, which may be a password's.
	invalidPartRE = regexp.MustCompile(`(invalid (?:port|URL escape) )\\*"(?:[^"\\]|\\.)*"`)
	// quotedKeyRE is a 32-byte key in hexadecimal inside quotes, as an error
	// says of a setting whose value it refuses. A digest logged as a value has
	// no quotes here.
	quotedKeyRE = regexp.MustCompile(`"[0-9A-Fa-f]{64}"`)
)

// secretKeys are attribute names whose value never reaches the log. Matched as
// substrings, lowercased: "refresh_token", "smtp_password" and "authorization"
// all land here without being listed one by one. A ticket is a credential for
// one use: whoever holds it before its owner used it is its owner.
var secretKeys = []string{
	"token", "ticket", "password", "secret", "authorization", "credential", "passphrase", "code_verifier",
}

const redacted = "[redacted]"

// redactURL masks what may carry a credential in the part of an address after
// "://". An address that is malformed where the host should be, or has an @
// past it, may be a password with a character nobody escaped: where it ends
// cannot be told, so nothing of it stays.
func redactURL(rest string) string {
	// What a sentence, or an escaped quote, puts right after an address is not
	// the address's own.
	address := strings.TrimRight(rest, `\,.;:)`)
	after := rest[len(address):]
	host, tail := address, ""
	if i := strings.IndexAny(address, "/?#"); i >= 0 {
		host, tail = address[:i], address[i:]
	}
	at := strings.LastIndexByte(host, '@')
	bare := host[at+1:]
	if !wellFormedHost(bare) || (host != bare || strings.Contains(host, ":")) && strings.Contains(tail, "@") {
		return redacted + after
	}
	if at >= 0 {
		host = redacted + "@" + bare
	}
	if i := strings.IndexAny(tail, "?#"); i >= 0 {
		tail = tail[:i+1] + redacted
	}
	return host + tail + after
}

// wellFormedHost reports whether host is a name or an address, with a port of
// digits if it has one.
func wellFormedHost(host string) bool {
	port := ""
	if strings.HasPrefix(host, "[") {
		end := strings.IndexByte(host, ']')
		if end < 0 {
			return false
		}
		port = host[end+1:]
	} else if i := strings.IndexByte(host, ':'); i >= 0 {
		port = host[i:]
	}
	return port == "" || port[0] == ':' && strings.Trim(port[1:], "0123456789") == ""
}

// Redact masks identifiers and credentials in s.
func Redact(s string) string {
	// Addresses first: the rules after them would change what they look like.
	if strings.Contains(s, "://") {
		s = quotedURLRE.ReplaceAllStringFunc(s, func(m string) string {
			scheme, rest, _ := strings.Cut(m[1:len(m)-1], "://")
			return `"` + scheme + "://" + redactURL(rest) + `"`
		})
		s = urlRE.ReplaceAllStringFunc(s, func(m string) string {
			scheme, rest, _ := strings.Cut(m, "://")
			return scheme + "://" + redactURL(rest)
		})
	}
	if strings.Contains(s, "=") {
		s = paramRE.ReplaceAllString(s, "${1}"+redacted)
		s = formRE.ReplaceAllString(s, "${1}"+redacted)
	}
	if strings.Contains(s, `"`) {
		s = invalidPartRE.ReplaceAllString(s, "${1}"+redacted)
		s = jsonRE.ReplaceAllString(s, "${1}"+redacted)
		s = quotedKeyRE.ReplaceAllString(s, `"`+redacted+`"`)
	}
	// After the addresses, never before: "basic https://" would lose the
	// scheme that says an address follows.
	s = xoauth2RE.ReplaceAllString(s, "$1 $2 "+redacted)
	s = bearerRE.ReplaceAllString(s, "$1 "+redacted)
	s = issuedKeyRE.ReplaceAllString(s, "$1."+redacted)
	s = apiKeyRE.ReplaceAllString(s, "$1."+redacted)
	s = prefixedSecretRE.ReplaceAllString(s, "${1}"+redacted)
	if strings.Contains(s, `"@`) {
		s = quotedEmailRE.ReplaceAllString(s, "$1$2…$3")
	}
	// Every way emailRE knows to write an @ has one of these.
	if strings.ContainsAny(s, "@%[(") {
		s = emailRE.ReplaceAllString(s, "$1…$2")
	}
	return s
}

// isSecretKey reports whether an attribute name promises a credential.
func isSecretKey(key string) bool {
	k := strings.ToLower(key)
	for _, needle := range secretKeys {
		if strings.Contains(k, needle) {
			return true
		}
	}
	return false
}

// redactAttr is the slog ReplaceAttr hook. A group matters only by its name:
// slog hands over its members one by one and never the group, so one that
// promises a credential would let each of them through. An address is an
// address however deeply it is nested.
//
// Every value that can carry text goes through Redact, not only strings. The
// commonest attribute in this codebase is "err", and an error is not a string
// to slog: it would reach the handler untouched. Errors are exactly where
// addresses turn up — an IMAP server's refusal names the login it refused,
// and Microsoft's AADSTS descriptions quote the account — so each one is
// rendered as the handler would render it, and masked.
func redactAttr(groups []string, a slog.Attr) slog.Attr {
	if isSecretKey(a.Key) || slices.ContainsFunc(groups, isSecretKey) {
		return slog.String(a.Key, redacted)
	}
	switch a.Value.Kind() {
	case slog.KindString:
		return slog.String(a.Key, Redact(a.Value.String()))
	case slog.KindAny:
		// fmt rather than a type switch on error: it calls Error or String
		// itself, and survives one that panics on a nil receiver.
		return slog.String(a.Key, Redact(fmt.Sprint(a.Value.Any())))
	}
	return a
}
