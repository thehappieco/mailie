// Package config loads configuration from the environment.
//
// Environment only, deliberately. Every secret this server holds — the key that
// unwraps stored OAuth refresh tokens above all — is one file away from being
// committed the moment configuration lives in a file that is pleasant to edit.
// Values arrive through the process environment, are never written back out,
// and String redacts them so a startup log cannot leak one.
//
// Accounts are not configuration: they are rows, created through the API, with
// their credentials encrypted at rest. What lives here is the handful of
// settings a deployment chooses once — where the data directory is, which OAuth
// client to authenticate as, what to listen on.
package config

import (
	"encoding/hex"
	"errors"
	"fmt"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

type Env string

const (
	EnvDev  Env = "dev"
	EnvProd Env = "prod"
)

func (e Env) IsProd() bool { return e == EnvProd }

type Config struct {
	Env Env

	// HTTPAddr carries the REST API and the SSE stream.
	// It defaults to loopback: this daemon can read every message in several
	// mailboxes and send mail as their owner, so binding it to the world is a
	// decision someone has to make on purpose.
	HTTPAddr string
	// MetricsAddr serves /metrics on a listener of its own when set, keeping
	// operational data off the port that answers mail queries.
	MetricsAddr string
	// TrustedProxies are the addresses whose X-Forwarded-For header names the
	// real client. Empty means the connection's own address is the client,
	// which is right for a loopback daemon and wrong behind a reverse proxy,
	// where every caller would otherwise share one rate limit.
	TrustedProxies []netip.Prefix

	// DataDir holds mail.db (plus its -wal and -shm), the lock file that stops
	// two daemons syncing the same database, and the attachment cache.
	DataDir string

	Credentials Credentials
	Google      OAuthClient
	Microsoft   OAuthClient
	// GoogleWeb and MicrosoftWeb are the console's OAuth registrations: web
	// clients with a real secret and a redirect to PublicURL. They sit beside
	// the installed clients above rather than replacing them, because a
	// refresh token belongs to the client that issued it and the CLI's
	// loopback flow needs a client that allows loopback redirects.
	GoogleWeb    OAuthClient
	MicrosoftWeb OAuthClient
	// CredentialsDir is CREDENTIALS_DIRECTORY, where a service manager puts
	// the files it hands the daemon at its start (systemd's LoadCredential=
	// and ImportCredential=): a client's sealed secret is one of them
	// (OAuthClient.SecretSealed). Empty anywhere else, a command run beside
	// the daemon with the same environment file included.
	CredentialsDir string
	Cache          Cache
	Webhooks       Webhooks
	Log            Log

	// DownloadSpoolBytes bounds what originals and attachments being
	// downloaded hold in the spool under DataDir at once. Each is fetched
	// whole before its first byte is sent and kept until the client has it,
	// on the disk that also holds the database; past this, a download is
	// answered 429 until another ends.
	DownloadSpoolBytes int64

	// WebDir is a built console, served at the root: an edition's, such as
	// the hosted service's app (this repository builds none). Empty, the
	// default, serves the API only, which is what a self-hosted server does.
	WebDir string
	// PublicURL is the origin a browser uses to reach the console, such as
	// https://console.mailie.example. It is the single source for the
	// web OAuth redirect and for invite links, and is never derived from a
	// request's Host or X-Forwarded-* headers, which the caller controls.
	PublicURL string
	// ConnectSrc are origins the console's pages may connect to besides
	// their own (MAIL_CONNECT_SRC), added to the connect-src of the policy
	// internal/webui sends: each a scheme and a host (a name or an IPv4
	// address: a CSP source cannot hold an IPv6 one), optionally a port, as
	// a browser writes an origin. Empty, the default, leaves connect-src at
	// 'self', where the console and the API share one origin and a page
	// talks to nothing else.
	ConnectSrc []string
	// AccountAllowPrivate lets mail accounts point at loopback, private,
	// link-local or CGNAT addresses. Off by default: a host somebody typed
	// in for a mailbox is a server-side connection to wherever they chose,
	// which is the shape of every SSRF.
	AccountAllowPrivate bool

	// AdminAPI mounts the instance-key routes (/v1/apikeys). Off by default:
	// an endpoint that mints credentials is not something to leave answering
	// by accident. `apikey create|list|revoke` are clients of these routes;
	// with them off, only `apikey create --bootstrap`, with the daemon
	// stopped, issues a key.
	AdminAPI bool
	// AdminKey is the key the CLI presents to the daemon. The CLI is a REST
	// client because only the daemon holds the sync workers, the token sources
	// and the OAuth callback listener.
	AdminKey string

	// MicrosoftDeviceCode offers the device-code flow for Microsoft accounts.
	// Off by default because Entra security defaults block it outright, and a
	// flow that fails for most tenants is worse than no flow at all.
	MicrosoftDeviceCode bool
	// KeysMaySend lets a workspace's API keys send email, where the key
	// holds the send flag on the mailbox and has the send scope. On by
	// default, under the default key terms (DefaultKeyTermsVersion), which
	// say a key may send.
	// Off, for an edition whose key terms do not cover sending, the send
	// scope is refused when a key is created and every send by a workspace
	// key is refused; instance keys are the operator's and are not affected.
	// A deployment whose MAIL_CONSENT_VERSION_KEYS names other terms sets it
	// itself: only those terms say whether a key may send, so no default
	// stands for them.
	KeysMaySend bool
	// PasswordSignIn is whether people sign in to this server with a
	// zero-knowledge password (MAIL_PASSWORD_SIGN_IN, docs/key-scheme.md):
	// the challenge, signing in and signing up, recovering and resetting a
	// password, and inviting people, to the instance or into a team. Off,
	// the default, this server has no people: its operator acts with API
	// keys made with its command line, every one of those routes is refused,
	// a session token is refused as an unknown one is, and no salt key is
	// made. A binary whose people sign in only through an extension
	// (app.Options.ExternalSignInOnly) has people whatever this says, and
	// never a password.
	PasswordSignIn bool
	// KeysActUnderCreatorConsent holds a workspace key's actions to its
	// creator's own actions consent as well: the key acts only while the
	// person who created it allows actions at the current revision (and is
	// active). Off by default, under the default key terms, which say the
	// key terms cover what a key does. On, for an edition whose key
	// terms promise that a key acts only while its person allows actions.
	// Like MAIL_KEYS_MAY_SEND, a deployment whose MAIL_CONSENT_VERSION_KEYS
	// names other terms sets it itself.
	KeysActUnderCreatorConsent bool
	// Consent names the revisions of the texts a person agrees to (see
	// ConsentVersions).
	Consent ConsentVersions
	// RetiredMCP names the variables of an earlier release's MCP server that
	// this environment sets to something that asks for MCP: MAIL_MCP_HTTP
	// or MAIL_MCP_ELICIT_SEND set to anything but a false value, and
	// MAIL_MCP_KEY set at all. This server serves no MCP of its own, neither
	// at /mcp nor over standard input and output: MCP comes through the
	// hosted service, once a server is connected to it. Nothing refuses
	// them; the daemon says once at start which are set, by name, never by
	// value. A false one asks for nothing: MAIL_MCP_HTTP=false says what
	// this server does anyway.
	RetiredMCP []string
	// IMAPDebug tees the raw IMAP protocol to the log. It carries mail, the
	// XOAUTH2 line, which contains a bearer token, and whatever a server
	// repeats of a password after the login, which alone is left out: Load
	// refuses it in prod.
	IMAPDebug bool
}

// Credentials says what seals the stored account credentials and the
// send-hash root: the keyring of MAIL_CREDENTIAL_KEY_HEX, the self-hosted
// default, or an AWS KMS key (MAIL_CREDENTIAL_KMS_KEY_ARN).
//
// Keys are numbered because the envelope carries the id that sealed it: adding
// a new key and rewrapping rows is then a background job rather than a flag
// day, and a daemon can read rows written under keys it no longer encrypts
// with. With a KMS key the keyring seals nothing: the keys given only open
// what they sealed before, until `rewrap-credentials` has moved it. The way
// back is the other way round (KMSOpensOnly): the keyring seals, and the KMS
// key only opens what it sealed, until a rewrap has moved that.
type Credentials struct {
	// ActiveKeyID is MAIL_CREDENTIAL_KEY_ID, the id of MAIL_CREDENTIAL_KEY_HEX.
	ActiveKeyID uint8
	// Keys maps key id to a 32-byte AES-256 key, including the active one.
	// With a KMS key it may be empty.
	Keys map[uint8][]byte
	// KMSKeyARN is MAIL_CREDENTIAL_KMS_KEY_ARN: when set, the AWS KMS key
	// under whose data keys every credential and the send-hash root are
	// sealed (THCSEAL envelopes, a data key each, under an encryption
	// context that names the deployment, MAIL_ENV). Always a key's ARN,
	// never an alias, which whoever may update aliases could point at
	// another key.
	KMSKeyARN string
	// KMSRegion is the region of KMSKeyARN, taken from it: a KMS key answers
	// only in its own region.
	KMSRegion string
	// KMSOpensOnly is MAIL_CREDENTIAL_SEALER=keyring beside a KMS key: the
	// way back from it. The keyring of MAIL_CREDENTIAL_KEY_HEX seals, and the
	// KMS key, still checked at start, only opens what it sealed, until
	// `rewrap-credentials` has moved every row back under the keyring and
	// MAIL_CREDENTIAL_KMS_KEY_ARN can go.
	KMSOpensOnly bool
}

// The sealers Credentials.Sealer names, and MAIL_CREDENTIAL_SEALER takes.
const (
	SealerKeyring = "keyring"
	SealerAWSKMS  = "aws-kms"
)

// Sealer names what seals: SealerAWSKMS with a KMS key, unless it only
// opens, and SealerKeyring otherwise.
func (c Credentials) Sealer() string {
	if c.KMSKeyARN != "" && !c.KMSOpensOnly {
		return SealerAWSKMS
	}
	return SealerKeyring
}

// OAuthClient is a client registration. For the installed clients the Google
// "Desktop app" secret is stored because Google issues one, but it protects
// nothing: the loopback redirect plus PKCE is what makes the flow safe. The web
// clients' secrets are real ones.
type OAuthClient struct {
	ClientID     string
	ClientSecret string
	// SecretSealed names the file under CredentialsDir that holds the
	// client's secret sealed (secrets.OAuthClient), in place of
	// ClientSecret: a web client's alone, and only where the credentials are
	// sealed by a key service. A name, never a secret, and Load never opens
	// the file: only the daemon does, at its start.
	SecretSealed string
	Tenant       string // Microsoft only; "common" covers work and personal accounts
}

func (c OAuthClient) Configured() bool { return c.ClientID != "" }

// describe says whether a web client is configured and how its secret is
// kept, for String: never the secret, nor the file's name, which is a value
// somebody may have pasted a secret into.
func (c OAuthClient) describe() string {
	if c.Configured() && c.SecretSealed != "" {
		return "sealed"
	}
	return configured(c.Configured())
}

type Cache struct {
	// BodyMaxBytes bounds the cached message bodies held in the database.
	BodyMaxBytes int64
	// AttachMaxBytes bounds the attachment files on disk.
	AttachMaxBytes int64
}

type Webhooks struct {
	// AllowHTTP permits cleartext webhook URLs. Payloads carry subjects and
	// sender addresses, so this is a development convenience.
	AllowHTTP bool
	// AllowPrivate permits webhook URLs that resolve to loopback or private
	// address space. Off by default: a webhook is a server-side fetch of a
	// user-supplied URL, which is the shape of every SSRF.
	AllowPrivate bool
}

type Log struct {
	Level  string // debug | info | warn | error
	Format string // json | text
}

const (
	defaultHTTPAddr       = "127.0.0.1:8080"
	defaultBodyCacheBytes = 512 << 20
	defaultAttachBytes    = 2 << 30
	defaultDownloadSpool  = 1 << 30
	credentialKeyLen      = 32
)

// Load reads configuration from the environment and validates it.
//
// It returns every problem at once rather than the first: a misconfigured
// deployment should be fixable in one pass, not one restart per typo.
func Load() (Config, error) {
	var errs []error
	bad := func(format string, a ...any) { errs = append(errs, fmt.Errorf(format, a...)) }

	env := Env(str("MAIL_ENV", string(EnvDev)))
	if env != EnvDev && env != EnvProd {
		bad("MAIL_ENV: want %q or %q, got %q", EnvDev, EnvProd, env)
	}

	cfg := Config{
		Env:                        env,
		HTTPAddr:                   str("MAIL_HTTP_ADDR", defaultHTTPAddr),
		MetricsAddr:                str("MAIL_METRICS_ADDR", ""),
		TrustedProxies:             prefixes("MAIL_TRUSTED_PROXIES", &errs),
		DataDir:                    dataDir(&errs),
		Credentials:                credentials(&errs),
		Google:                     OAuthClient{ClientID: str("MAIL_GOOGLE_CLIENT_ID", ""), ClientSecret: str("MAIL_GOOGLE_CLIENT_SECRET", "")},
		Microsoft:                  OAuthClient{ClientID: str("MAIL_MICROSOFT_CLIENT_ID", ""), Tenant: str("MAIL_MICROSOFT_TENANT", "common")},
		GoogleWeb:                  webClient("MAIL_GOOGLE_WEB_CLIENT", ""),
		MicrosoftWeb:               webClient("MAIL_MICROSOFT_WEB_CLIENT", str("MAIL_MICROSOFT_TENANT", "common")),
		CredentialsDir:             str("CREDENTIALS_DIRECTORY", ""),
		WebDir:                     webDir(&errs),
		PublicURL:                  publicURL(env, &errs),
		ConnectSrc:                 connectSrc(env, &errs),
		AccountAllowPrivate:        boolean("MAIL_ACCOUNT_ALLOW_PRIVATE", false, &errs),
		Cache:                      Cache{BodyMaxBytes: bytes("MAIL_CACHE_BODY_MAX_BYTES", defaultBodyCacheBytes, &errs), AttachMaxBytes: bytes("MAIL_CACHE_ATTACH_MAX_BYTES", defaultAttachBytes, &errs)},
		DownloadSpoolBytes:         bytes("MAIL_DOWNLOAD_SPOOL_MAX_BYTES", defaultDownloadSpool, &errs),
		Webhooks:                   Webhooks{AllowHTTP: boolean("MAIL_WEBHOOK_ALLOW_HTTP", false, &errs), AllowPrivate: boolean("MAIL_WEBHOOK_ALLOW_PRIVATE", false, &errs)},
		Log:                        Log{Level: str("MAIL_LOG_LEVEL", "info"), Format: str("MAIL_LOG_FORMAT", defaultLogFormat(env))},
		AdminAPI:                   boolean("MAIL_ADMIN_API", false, &errs),
		AdminKey:                   str("MAIL_ADMIN_KEY", ""),
		MicrosoftDeviceCode:        boolean("MAIL_MICROSOFT_DEVICE_CODE", false, &errs),
		KeysMaySend:                boolean("MAIL_KEYS_MAY_SEND", true, &errs),
		PasswordSignIn:             boolean("MAIL_PASSWORD_SIGN_IN", false, &errs),
		KeysActUnderCreatorConsent: boolean("MAIL_KEYS_ACT_UNDER_CREATOR_CONSENT", false, &errs),
		Consent:                    consentVersions(&errs),
		RetiredMCP:                 retiredMCP(),
		IMAPDebug:                  boolean("MAIL_IMAP_DEBUG", false, &errs),
	}

	errs = append(errs, cfg.Log.validate()...)

	// The default key terms say a key may send; other terms say what they
	// say, and a daemon serving them is told, never assumed.
	if v, _ := os.LookupEnv("MAIL_KEYS_MAY_SEND"); v == "" && cfg.Consent.Keys != DefaultKeyTermsVersion {
		bad("MAIL_KEYS_MAY_SEND: set it to true or false: MAIL_CONSENT_VERSION_KEYS names key terms other " +
			"than the default ones, and only those terms say whether an API key may send")
	}
	if v, _ := os.LookupEnv("MAIL_KEYS_ACT_UNDER_CREATOR_CONSENT"); v == "" && cfg.Consent.Keys != DefaultKeyTermsVersion {
		bad("MAIL_KEYS_ACT_UNDER_CREATOR_CONSENT: set it to true or false: MAIL_CONSENT_VERSION_KEYS names key terms " +
			"other than the default ones, and only those terms say whether a key acts under its creator's actions consent")
	}

	// Google issues a client secret for Desktop clients and the token endpoint
	// may ask for it, so it is accepted — but on its own it configures nothing.
	if cfg.Google.ClientSecret != "" && cfg.Google.ClientID == "" {
		bad("MAIL_GOOGLE_CLIENT_SECRET is set without MAIL_GOOGLE_CLIENT_ID")
	}
	if cfg.Microsoft.Tenant == "" {
		bad("MAIL_MICROSOFT_TENANT: must not be empty (use \"common\" for work and personal accounts)")
	}

	// A web client is a confidential client: without its secret the token
	// endpoint refuses every code, and without an origin there is nowhere to
	// redirect to. Half a configuration is an error rather than a flow that
	// fails at the last step of somebody's consent. The secret comes in one
	// of two forms, never both: which one the daemon used would be a guess.
	for _, web := range []struct {
		prefix string
		client OAuthClient
	}{
		{"MAIL_GOOGLE_WEB_CLIENT", cfg.GoogleWeb},
		{"MAIL_MICROSOFT_WEB_CLIENT", cfg.MicrosoftWeb},
	} {
		switch inClear, sealed := web.client.ClientSecret != "", web.client.SecretSealed != ""; {
		case inClear && sealed:
			bad("%s_SECRET and %s_SECRET_SEALED: set only one", web.prefix, web.prefix)
		case web.client.ClientID == "" && (inClear || sealed):
			bad("%s_ID is unset: a client's secret needs the client's ID", web.prefix)
		case web.client.ClientID != "" && !inClear && !sealed:
			bad("%s_ID needs %s_SECRET or %s_SECRET_SEALED", web.prefix, web.prefix, web.prefix)
		}
		if web.client.SecretSealed != "" {
			// The value is never repeated: a secret pasted here by mistake
			// would be printed.
			if !ValidCredentialName(web.client.SecretSealed) {
				bad("%s_SECRET_SEALED: want the name of a file in CREDENTIALS_DIRECTORY, 1 to 128 of "+
					"[A-Za-z0-9._-] not starting with a dot, never the secret itself", web.prefix)
			}
			// Beside a keyring the environment holds the key that opens it:
			// the secret would be no better kept than in clear.
			if cfg.Credentials.Sealer() != SealerAWSKMS {
				bad("%s_SECRET_SEALED: only where a key service seals the credentials "+
					"(MAIL_CREDENTIAL_KMS_KEY_ARN); use %s_SECRET", web.prefix, web.prefix)
			}
		}
		// Only when it is unset: a malformed one has its own complaint already,
		// and a second one here would send the operator looking for a
		// variable they did set.
		if web.client.ClientID != "" && cfg.PublicURL == "" && str("MAIL_PUBLIC_URL", "") == "" {
			bad("%s_ID: a web client needs MAIL_PUBLIC_URL, the origin its redirect points at", web.prefix)
		}
	}

	if env.IsProd() {
		if cfg.IMAPDebug {
			bad("MAIL_IMAP_DEBUG: the raw IMAP trace contains access tokens, passwords " +
				"and messages, and is not allowed in prod")
		}
		if cfg.Webhooks.AllowHTTP {
			bad("MAIL_WEBHOOK_ALLOW_HTTP: refusing to deliver message metadata in cleartext in prod")
		}
	}

	if len(errs) > 0 {
		return Config{}, fmt.Errorf("config: %w", errors.Join(errs...))
	}
	return cfg, nil
}

// webClient reads a console's OAuth client from the variables that start with
// prefix: its id, and its secret in clear (_SECRET) or sealed in a file whose
// name _SECRET_SEALED is.
func webClient(prefix, tenant string) OAuthClient {
	return OAuthClient{
		ClientID:     str(prefix+"_ID", ""),
		ClientSecret: str(prefix+"_SECRET", ""),
		SecretSealed: str(prefix+"_SECRET_SEALED", ""),
		Tenant:       tenant,
	}
}

// googleSecretPrefix is what every secret Google makes for an OAuth client
// starts with.
const googleSecretPrefix = "GOCSPX-"

// ValidCredentialName reports whether name is one a file of the credentials
// directory has here: 1 to 128 of [A-Za-z0-9._-], not starting with a dot, so
// it names a file of that directory alone and nothing hidden. A file's name
// is logged, and a secret of Google's pasted in its place is spelt as one, so
// what starts as those do is refused (Microsoft's hold a '~').
func ValidCredentialName(name string) bool {
	if name == "" || len(name) > 128 || name[0] == '.' || strings.HasPrefix(name, googleSecretPrefix) {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && (c < '0' || c > '9') && c != '.' && c != '_' && c != '-' {
			return false
		}
	}
	return true
}

// retiredVariables are the variables of an earlier release's MCP server, in
// the order RetiredMCP names them, each with whether a value of it asks for
// MCP.
var retiredVariables = []struct {
	name string
	asks func(string) bool
}{
	{"MAIL_MCP_HTTP", notFalse},
	{"MAIL_MCP_KEY", func(string) bool { return true }},
	{"MAIL_MCP_ELICIT_SEND", notFalse},
}

// retiredMCP names the retired MCP variables set to something that asks for
// MCP. An empty one is unset, as every variable here is.
func retiredMCP() []string {
	var out []string
	for _, v := range retiredVariables {
		if value := os.Getenv(v.name); value != "" && v.asks(value) {
			out = append(out, v.name)
		}
	}
	return out
}

// notFalse is a value that is not one strconv.ParseBool reads as false: true,
// or something that is no boolean at all.
func notFalse(v string) bool {
	b, err := strconv.ParseBool(v)
	return err != nil || b
}

// webDir resolves the built console's directory. Whether it holds a console is
// checked when the daemon starts, which carries on without one.
func webDir(errs *[]error) string {
	v := str("MAIL_WEB_DIR", "")
	if v == "" {
		return ""
	}
	abs, err := filepath.Abs(v)
	if err != nil {
		*errs = append(*errs, fmt.Errorf("MAIL_WEB_DIR: %w", err))
		return v
	}
	return abs
}

// publicURL reads the console's origin: a scheme and a host, optionally a
// port, and nothing else. A path would make "the origin" ambiguous for the
// OAuth redirect and the invite links built from it, and cleartext is only
// accepted where it never crosses a network.
func publicURL(env Env, errs *[]error) string {
	raw := str("MAIL_PUBLIC_URL", "")
	if raw == "" {
		return ""
	}
	bad := func(format string, a ...any) string {
		*errs = append(*errs, fmt.Errorf("MAIL_PUBLIC_URL: "+format, a...))
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil {
		return bad("%s is not a URL", quoteOrigin(raw))
	}
	switch {
	case u.Scheme != "http" && u.Scheme != "https":
		return bad("want http:// or https://, got %s", quoteOrigin(raw))
	case u.Host == "" || u.Hostname() == "":
		return bad("%s has no host", quoteOrigin(raw))
	case strings.HasSuffix(u.Host, ":"):
		// url.Parse accepts it, and the redirect_uri built from it would
		// then match no URI anyone registered.
		return bad("%s has an empty port", quoteOrigin(raw))
	case u.Port() != "" && !validPort(u.Port()):
		return bad("%s: port must be 1-65535", quoteOrigin(raw))
	case u.User != nil:
		return bad("%s must not carry credentials", quoteOrigin(raw))
	case u.RawQuery != "" || u.Fragment != "" || strings.HasSuffix(raw, "?") || strings.HasSuffix(raw, "#"):
		return bad("%s must be an origin, without a query or fragment", quoteOrigin(raw))
	case u.Path != "" && u.Path != "/":
		return bad("%s must be an origin, without a path: the console is served at the root", quoteOrigin(raw))
	case u.Scheme == "http" && !IsLoopbackHost(u.Hostname()) && !localhostName(u.Hostname()):
		// A name under .localhost never leaves the machine either (RFC 6761,
		// and browsers treat it as a secure context), as MAIL_CONNECT_SRC
		// accepts; it lets a development console share a parent domain with
		// another development site.
		return bad("http is only allowed for localhost, a name under .localhost, 127.0.0.1 or [::1]; use https for %q", u.Host)
	case u.Scheme == "http" && env.IsProd():
		return bad("prod requires https")
	}
	// The origin as a browser writes it: without the scheme's default port,
	// so the redirect_uri built from it is the one a provider has registered.
	host := strings.ToLower(u.Host)
	if (u.Scheme == "https" && u.Port() == "443") || (u.Scheme == "http" && u.Port() == "80") {
		host = strings.TrimSuffix(host, ":"+u.Port())
	}
	return u.Scheme + "://" + host
}

// quoteOrigin quotes a value an origin was expected in, for a complaint about
// it. One with an @ may hold a password, and with its scheme mistyped nothing
// would recognise it in the log: it is not quoted.
func quoteOrigin(raw string) string {
	if strings.Contains(raw, "@") {
		return "an address with an @"
	}
	return strconv.Quote(raw)
}

// connectSrc reads the origins the console may also connect to: a list
// separated by spaces, each an origin as publicURL reads one, without a path,
// a query, a fragment or credentials, and without the wildcards a CSP source
// could hold, so that each names exactly one origin. Cleartext is only
// accepted for an origin that never leaves the machine (loopback, or a name
// under .localhost), and never in prod. Each comes back as a browser writes
// it, lower case and without the scheme's default port, once.
func connectSrc(env Env, errs *[]error) []string {
	var out []string
	for _, raw := range strings.Fields(os.Getenv("MAIL_CONNECT_SRC")) {
		origin, complaint := connectOrigin(env, raw)
		if complaint != "" {
			*errs = append(*errs, fmt.Errorf("MAIL_CONNECT_SRC: %s: %s", quoteOrigin(raw), complaint))
			continue
		}
		if !slices.Contains(out, origin) {
			out = append(out, origin)
		}
	}
	return out
}

// connectOrigin is raw as an origin, or why it is not one.
func connectOrigin(env Env, raw string) (string, string) {
	if strings.Contains(raw, "*") {
		return "", "wildcards are not allowed; list each origin"
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", "not a URL"
	}
	host := strings.ToLower(u.Hostname())
	switch {
	case u.Scheme != "http" && u.Scheme != "https":
		return "", "want https://, or http:// for loopback"
	case u.Opaque != "" || u.Host == "" || host == "":
		return "", "no host"
	case strings.HasSuffix(u.Host, ":"):
		return "", "empty port"
	case u.Port() != "" && !validPort(u.Port()):
		return "", "port must be 1-65535"
	case u.User != nil:
		return "", "must not carry credentials"
	case u.RawQuery != "" || u.Fragment != "" || strings.ContainsAny(raw, "?#"):
		return "", "must be an origin, without a query or fragment"
	case u.Path != "" && u.Path != "/":
		return "", "must be an origin, without a path"
	case isIPv6(host):
		// CSP's host-source has no brackets: a browser drops the source as
		// invalid, and the origin would be refused for all it was accepted.
		return "", "an IPv6 address cannot be a CSP source; use a name such as localhost"
	case !validHost(host):
		return "", "the host must be a DNS name or an IPv4 address"
	case u.Scheme == "http" && !IsLoopbackHost(host) && !strings.HasSuffix(host, ".localhost"):
		return "", "http is only allowed for loopback addresses and localhost names; use https"
	case u.Scheme == "http" && env.IsProd():
		return "", "prod requires https"
	}
	origin := strings.ToLower(u.Host)
	if (u.Scheme == "https" && u.Port() == "443") || (u.Scheme == "http" && u.Port() == "80") {
		origin = strings.TrimSuffix(origin, ":"+u.Port())
	}
	return u.Scheme + "://" + origin, ""
}

// isIPv6 reports whether host, without brackets, is an IPv6 address, with or
// without a zone, an IPv4-mapped one included.
func isIPv6(host string) bool {
	addr, err := netip.ParseAddr(host)
	return err == nil && addr.Is6()
}

// validHost reports whether host, in lower case and without brackets, is an
// IPv4 address or a DNS name of letters, digits and hyphens: what CSP's
// host-source can hold, and nothing that could end a source or start another.
func validHost(host string) bool {
	if addr, err := netip.ParseAddr(host); err == nil {
		return addr.Is4()
	}
	if len(host) > 253 {
		return false
	}
	for _, label := range strings.Split(host, ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, c := range label {
			if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
				return false
			}
		}
	}
	return true
}

func validPort(p string) bool {
	n, err := strconv.Atoi(p)
	return err == nil && n >= 1 && n <= 65535
}

// IsLoopbackHost reports whether a host name or address never leaves the
// machine: localhost, or a loopback address. It decides where cleartext is
// acceptable and where a daemon-side loopback OAuth listener can be reached by
// the browser.
func IsLoopbackHost(host string) bool {
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	if host == "localhost" {
		return true
	}
	addr, err := netip.ParseAddr(strings.Trim(host, "[]"))
	return err == nil && addr.Unmap().IsLoopback()
}

// localhostName reports whether host is a DNS name under .localhost, which
// never leaves the machine (RFC 6761): app.example.localhost, never
// localhost.example.com.
func localhostName(host string) bool {
	host = strings.ToLower(host)
	return strings.HasSuffix(host, ".localhost") && validHost(host)
}

// dataDir resolves where the database and the attachment cache live.
func dataDir(errs *[]error) string {
	if v := str("MAIL_DATA_DIR", ""); v != "" {
		abs, err := filepath.Abs(v)
		if err != nil {
			*errs = append(*errs, fmt.Errorf("MAIL_DATA_DIR: %w", err))
			return v
		}
		return abs
	}
	base, err := os.UserConfigDir()
	if err != nil {
		*errs = append(*errs, fmt.Errorf("MAIL_DATA_DIR is unset and the user config directory "+
			"could not be determined: %w", err))
		return ""
	}
	return filepath.Join(base, "mailserver")
}

// credentials reads what seals the credentials: the KMS key, if any, and the
// keyring's active key and previous ones. Without a KMS key the active key is
// required; with one every keyring key is optional, and only opens, unless
// MAIL_CREDENTIAL_SEALER=keyring has the keyring seal again and the KMS key
// only open (the way back), which needs the active key as well.
func credentials(errs *[]error) Credentials {
	out := Credentials{ActiveKeyID: 1, Keys: map[uint8][]byte{}}

	underKMS := str("MAIL_CREDENTIAL_KMS_KEY_ARN", "") != ""
	switch sealer := str("MAIL_CREDENTIAL_SEALER", ""); sealer {
	case "":
	case SealerAWSKMS:
		if !underKMS {
			*errs = append(*errs, errors.New("MAIL_CREDENTIAL_SEALER=aws-kms needs MAIL_CREDENTIAL_KMS_KEY_ARN"))
		}
	case SealerKeyring:
		// Beside a KMS key, the way back from it; without one, the default.
		out.KMSOpensOnly = underKMS
	default:
		*errs = append(*errs, fmt.Errorf("MAIL_CREDENTIAL_SEALER: want %q or %q, got %q",
			SealerKeyring, SealerAWSKMS, sealer))
	}
	if underKMS {
		arn := str("MAIL_CREDENTIAL_KMS_KEY_ARN", "")
		if region, err := KMSKeyRegion(arn); err != nil {
			*errs = append(*errs, fmt.Errorf("MAIL_CREDENTIAL_KMS_KEY_ARN: %w", err))
		} else {
			out.KMSKeyARN, out.KMSRegion = arn, region
		}
		// The env is part of every envelope's encryption context: one sealed
		// under dev does not open under prod. A default would choose it for
		// the operator, and change under them the day they set it.
		if str("MAIL_ENV", "") == "" {
			*errs = append(*errs, fmt.Errorf("MAIL_ENV is required with MAIL_CREDENTIAL_KMS_KEY_ARN: it is part "+
				"of every envelope's encryption context (%q or %q), and an envelope sealed under one does not "+
				"open under the other", EnvDev, EnvProd))
		}
	}

	if v := str("MAIL_CREDENTIAL_KEY_ID", ""); v != "" {
		id, err := strconv.ParseUint(v, 10, 8)
		if err != nil || id == 0 {
			*errs = append(*errs, errors.New("MAIL_CREDENTIAL_KEY_ID: want a number between 1 and 255"))
		} else {
			out.ActiveKeyID = uint8(id)
		}
	}

	raw := str("MAIL_CREDENTIAL_KEY_HEX", "")
	switch key, err := decodeKey(raw); {
	case raw == "" && out.KMSOpensOnly:
		*errs = append(*errs, errors.New("MAIL_CREDENTIAL_KEY_HEX is required with MAIL_CREDENTIAL_SEALER=keyring: "+
			"it seals every credential again, while MAIL_CREDENTIAL_KMS_KEY_ARN only opens what the KMS key sealed"))
	case raw == "" && underKMS:
	case raw == "":
		*errs = append(*errs, errors.New("MAIL_CREDENTIAL_KEY_HEX is required: "+
			"it encrypts every stored refresh token and IMAP password "+
			"(generate one with `openssl rand -hex 32`), unless MAIL_CREDENTIAL_KMS_KEY_ARN names an AWS KMS key "+
			"to seal them with"))
	case err != nil:
		*errs = append(*errs, fmt.Errorf("MAIL_CREDENTIAL_KEY_HEX: %w", err))
	default:
		out.Keys[out.ActiveKeyID] = key
	}

	// Previous keys are needed while a rewrap is in flight, and after a
	// restore from a backup taken before a rotation: they decrypt rows that
	// have not been re-sealed under the active key yet. Under a KMS key
	// without MAIL_CREDENTIAL_KEY_HEX, no id is taken: every keyring key is a
	// previous one.
	activeTaken := raw != "" || !underKMS
	//
	// No complaint here quotes what it refuses: a forgotten id, or one on the
	// wrong side of the colon, would put a key in it, and from there in the
	// log of whatever starts this program.
	for i, part := range strings.Split(str("MAIL_CREDENTIAL_PREVIOUS_KEYS", ""), ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		idStr, keyStr, ok := strings.Cut(part, ":")
		if !ok {
			*errs = append(*errs, fmt.Errorf("MAIL_CREDENTIAL_PREVIOUS_KEYS: entry %d is not <id>:<hex>", i+1))
			continue
		}
		id, err := strconv.ParseUint(strings.TrimSpace(idStr), 10, 8)
		if err != nil || id == 0 {
			*errs = append(*errs, fmt.Errorf("MAIL_CREDENTIAL_PREVIOUS_KEYS: entry %d does not start with a key id between 1 and 255", i+1))
			continue
		}
		key, err := decodeKey(strings.TrimSpace(keyStr))
		if err != nil {
			*errs = append(*errs, fmt.Errorf("MAIL_CREDENTIAL_PREVIOUS_KEYS: key %d: %w", id, err))
			continue
		}
		if uint8(id) == out.ActiveKeyID && activeTaken {
			*errs = append(*errs, fmt.Errorf("MAIL_CREDENTIAL_PREVIOUS_KEYS: key id %d is also the active key id", id))
			continue
		}
		out.Keys[uint8(id)] = key
	}
	return out
}

func decodeKey(v string) ([]byte, error) {
	key, err := hex.DecodeString(strings.TrimSpace(v))
	if err != nil {
		return nil, errors.New("not valid hex")
	}
	if len(key) != credentialKeyLen {
		return nil, fmt.Errorf("want %d bytes (%d hex characters), got %d", credentialKeyLen, credentialKeyLen*2, len(key))
	}
	return key, nil
}

// DatabasePath is the SQLite file inside the data directory.
func (c Config) DatabasePath() string { return filepath.Join(c.DataDir, "mail.db") }

// LockPath is the file whose exclusive lock marks a running daemon. Two
// daemons on one database would each drive their own IMAP sessions and fight
// over the same UID state.
func (c Config) LockPath() string { return filepath.Join(c.DataDir, "mailserver.lock") }

// AttachmentDir holds cached attachment blobs, named by content hash.
func (c Config) AttachmentDir() string { return filepath.Join(c.DataDir, "att") }

// SpoolDir holds partially fetched body sections. A fetch is spooled here
// while the IMAP connection is held, so no reader bound to a live connection
// is ever handed to an HTTP client.
func (c Config) SpoolDir() string { return filepath.Join(c.DataDir, "tmp") }

// describeSealer is what seals, and whether a KMS key only opens beside it.
func (c Credentials) describeSealer() string {
	if c.KMSOpensOnly && c.KMSKeyARN != "" {
		return SealerKeyring + ",opens:" + SealerAWSKMS
	}
	return c.Sealer()
}

// String renders the configuration for startup logs with every secret removed.
// What seals the credentials is named by its kind (credential_sealer), and a
// KMS key not by its ARN, as Backup.String keeps the account id out of log
// aggregators; the keyring's keys by their ids, the one that seals marked.
func (c Config) String() string {
	ids := make([]int, 0, len(c.Credentials.Keys))
	for id := range c.Credentials.Keys {
		ids = append(ids, int(id))
	}
	slices.Sort(ids)
	keys := make([]string, 0, len(ids))
	for _, id := range ids {
		mark := ""
		// Under a KMS key that seals, no keyring key does.
		if id == int(c.Credentials.ActiveKeyID) && c.Credentials.Sealer() == SealerKeyring {
			mark = "*"
		}
		keys = append(keys, strconv.Itoa(id)+mark)
	}
	return fmt.Sprintf(
		"env=%s http=%s metrics=%s data=%s credential_sealer=%s credential_keys=%s google=%s microsoft=%s/%s "+
			"google_web=%s microsoft_web=%s public_url=%s web=%s account_allow_private=%t "+
			"microsoft_device_code=%t admin_api=%t password_sign_in=%t keys_may_send=%t "+
			"consent_versions=sync:%s,actions:%s,send:%s,keys:%s "+
			"download_spool=%dMiB log=%s/%s",
		c.Env, c.HTTPAddr, orDefault(c.MetricsAddr, "inline"), c.DataDir,
		c.Credentials.describeSealer(), orDefault(strings.Join(keys, ","), "none"),
		configured(c.Google.Configured()), configured(c.Microsoft.Configured()), c.Microsoft.Tenant,
		c.GoogleWeb.describe(), c.MicrosoftWeb.describe(),
		orDefault(c.PublicURL, "unset"), orDefault(c.WebDir, "off"), c.AccountAllowPrivate,
		c.MicrosoftDeviceCode, c.AdminAPI, c.PasswordSignIn, c.KeysMaySend,
		c.Consent.Sync, c.Consent.Actions, c.Consent.Send, c.Consent.Keys,
		c.DownloadSpoolBytes>>20, c.Log.Level, c.Log.Format,
	) + connectSrcField(c.ConnectSrc)
}

// connectSrcField is the console's extra origins for String, only when there
// are some: without them the line is what it always was. Separated by spaces,
// as the variable is: the log reads a comma after a port as part of a
// malformed address, and masks all of it.
func connectSrcField(origins []string) string {
	if len(origins) == 0 {
		return ""
	}
	return " connect_src=" + strings.Join(origins, " ")
}

func configured(ok bool) string {
	if ok {
		return "set"
	}
	return "unset"
}

func defaultLogFormat(e Env) string {
	if e.IsProd() {
		return "json"
	}
	return "text"
}

func orDefault(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

func str(key, def string) string {
	if v, ok := os.LookupEnv(key); ok && v != "" {
		return v
	}
	return def
}

// bytes reads a byte count, accepting a plain number or a K/M/G suffix.
func bytes(key string, def int64, errs *[]error) int64 {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return def
	}
	mult := int64(1)
	switch last := raw[len(raw)-1]; last {
	case 'k', 'K':
		mult, raw = 1<<10, raw[:len(raw)-1]
	case 'm', 'M':
		mult, raw = 1<<20, raw[:len(raw)-1]
	case 'g', 'G':
		mult, raw = 1<<30, raw[:len(raw)-1]
	}
	n, err := strconv.ParseInt(strings.TrimSpace(raw), 10, 64)
	if err != nil || n <= 0 {
		*errs = append(*errs, fmt.Errorf("%s: want a positive byte count, "+
			"optionally suffixed K, M or G, got %q", key, os.Getenv(key)))
		return def
	}
	return n * mult
}

// prefixes reads a comma-separated list of addresses or CIDR blocks.
func prefixes(key string, errs *[]error) []netip.Prefix {
	var out []netip.Prefix
	for _, part := range strings.Split(os.Getenv(key), ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if p, err := netip.ParsePrefix(part); err == nil {
			out = append(out, p)
			continue
		}
		addr, err := netip.ParseAddr(part)
		if err != nil {
			*errs = append(*errs, fmt.Errorf("%s: %q is not an address or a CIDR block", key, part))
			continue
		}
		out = append(out, netip.PrefixFrom(addr, addr.BitLen()))
	}
	return out
}

func boolean(key string, def bool, errs *[]error) bool {
	v, ok := os.LookupEnv(key)
	if !ok || v == "" {
		return def
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		*errs = append(*errs, fmt.Errorf("%s: %q is not a boolean", key, v))
		return def
	}
	return b
}
