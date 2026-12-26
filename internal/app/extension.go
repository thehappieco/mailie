package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/thehappieco/mailie/internal/api"
	"github.com/thehappieco/mailie/internal/config"
	"github.com/thehappieco/mailie/internal/ratelimit"
	"github.com/thehappieco/mailie/internal/secrets"
	"github.com/thehappieco/mailie/internal/service"
)

// Extension adds routes to the daemon's listener. It runs once, at start,
// after the service is built and before anything listens, and mounts its
// handlers on r. An error stops the daemon from starting, as a route that is
// refused does. Its context ends when the daemon stops, whatever stops it:
// anything the extension starts must stop then. Work it does in the
// background for as long as the daemon runs it asks for with Deps.Go, which
// the daemon waits for before it closes the database; it never waits for a
// goroutine the extension starts on its own.
//
// Its routes are mounted beside the core's and before the console's
// catch-all, which they take precedence over; what a route takes below a
// prefix and does not answer it hands back to that catch-all (Deps.Console).
// A route is refused when the mux refuses its pattern (malformed, or a nil
// handler), when it duplicates or conflicts with a route already mounted,
// when it would take a request a core route answers (a pattern more specific
// than a core one, such as "GET /v1/accounts/mine" beside
// "GET /v1/accounts/{id}", or "GET /mcp" beside "/mcp"), when it claims the
// root ("/", "/{$}", with or without a method), which is the console's, and
// when it names a host. The mux tries a pattern with a host before every
// pattern without one and never reports the two as a conflict, so
// "example.com/{path...}" would take the whole API for that Host; the core
// serves every host alike, and so do its extensions. The core's routes are
// judged as the daemon serves them with everything switched on (the
// instance-key routes, /metrics, beside the 404 it answers at /mcp and under
// it), so whether a route is accepted never depends on MAIL_ADMIN_API,
// MAIL_METRICS_ADDR or MAIL_WEB_DIR.
//
// An extension's handlers are its own: nothing of the core's middleware (the
// route timeouts, the body limits, the authentication, the metrics) wraps
// them.
type Extension func(ctx context.Context, r *Router, d Deps) error

// Deps is what an extension may use. It holds the service every core route
// goes through, and never the store, the sync engine or the account registry
// behind it: an extension decides nothing the service does not, authorization
// and account ownership included. An extension that signs people in through
// an identity provider calls Service.SignInExternal, and Service.PinIdentityKey
// for the keys it pins, under SignInLimits. Nor does it hold the daemon's
// sealer: OpenSecret opens an extension's own secrets with it, SealKey and
// OpenKey seal and open the keys it keeps in its own state, OpenOAuthClient
// opens its own OAuth clients' secrets, and nothing opens anything of the
// core's; nor the database: State keeps the extension's own state there, and
// nothing else.
type Deps struct {
	// Config is the daemon's configuration, as loaded.
	Config config.Config
	// Service is the use cases and all authorization.
	Service *service.Service
	// Log is the daemon's logger.
	Log *slog.Logger
	// Limits meters bearer traffic, the same buckets REST spends from: a
	// credential has one budget whichever way it comes in.
	Limits *ratelimit.Auth
	// SignInLimits meters sign-in, sign-up and password changes, the same
	// buckets the core's spend from: another way to sign in is not another
	// budget of guesses.
	SignInLimits *ratelimit.Auth
	// Metrics is the registry /metrics serves: an extension registers its
	// own collectors there, beside the core's, whose names it cannot take.
	Metrics prometheus.Registerer
	// Console is what the core mounts at "/", the console's catch-all: the
	// built console, its page documents with Options.Pages, or, when the
	// daemon serves none (MAIL_WEB_DIR unset, or a directory that holds no
	// console), the API's fallback for a path no route takes
	// (webui.Fallback: the API's JSON 404 under /v1, /mcp and /.well-known,
	// a plain 404 elsewhere). An extension whose route takes a prefix and
	// answers only part of what lies below it hands the rest back here,
	// unchanged, and it is answered as the catch-all answers it. Never nil in
	// Deps that Run made.
	Console http.Handler

	// run is what Go, OpenSecret, SealKey, OpenKey, OpenOAuthClient and State
	// reach. Only Run makes one.
	run *extensionRun
}

// ErrNoSealer says OpenSecret, SealKey, OpenKey or OpenOAuthClient was called
// on Deps that Run did not make, which have no sealer to seal or open with.
var ErrNoSealer = errors.New("app: no sealer: these Deps were not made by the daemon")

// ErrNoState says State was called on Deps that Run did not make, which have
// no database to keep it in.
var ErrNoState = errors.New("app: no state: these Deps were not made by the daemon")

// ErrStateName is an extension's state asked for under a name that is not
// 1 to 64 of a-z, 0-9, '_' and '-'.
var ErrStateName = errors.New("app: an extension's state is named by 1 to 64 of a-z, 0-9, '_' and '-'")

// Go asks the daemon to run fn in a goroutine of its own, on the extensions'
// context, once every extension has run and every route is mounted: work an
// extension does in the background for as long as the daemon runs. The
// daemon cancels that context when it stops, whatever stops it, and waits
// for fn to return, without a bound, as it waits for the sync engine, before
// the engine, the account registry and the database close: fn may use the
// service until it returns, and returns soon once its context ends.
//
// Only an extension, while it runs at start, asks for work. A Go once the
// start has begun (from a handler, from work already running, during the
// shutdown or after it) is dropped and logged at error, and fn never runs; so
// is a Go on Deps that Run did not make. name says which work in the logs.
func (d Deps) Go(name string, fn func(ctx context.Context)) {
	if d.run == nil {
		log := d.Log
		if log == nil {
			log = slog.Default()
		}
		log.Error("background work was asked of Deps the daemon did not make; it never runs", "work", name)
		return
	}
	d.run.ask(name, fn)
}

// OpenSecret opens an envelope sealed for secrets.ExtensionSecret(ref) with
// the daemon's own sealer, the one NewSealer built from the configuration,
// and for nothing else: an envelope sealed for another binding (another ref,
// a credential, the send-hash root) does not open, and says so
// (secrets.DoesNotOpen), and a ref no key service would take is
// secrets.ErrBinding. As for every sealer, any other error, a key service not
// reached, says nothing about the envelope. Deps that Run did not make have
// no sealer: ErrNoSealer.
func (d Deps) OpenSecret(ctx context.Context, ref string, envelope []byte) ([]byte, error) {
	if d.run == nil || d.run.sealer == nil {
		return nil, ErrNoSealer
	}
	return d.run.sealer.Open(ctx, secrets.ExtensionSecret(ref), envelope)
}

// SealKey seals a key or a credential the extension keeps in its own state
// (State), for secrets.ExtensionKey(ref) and for nothing else, with what the
// daemon's sealer seals with now. ref is the extension's name for it: part of
// what the envelope authenticates, so one moved to another name does not open
// there. A ref no key service would take is secrets.ErrBinding, and Deps that
// Run did not make have no sealer: ErrNoSealer.
//
// `rewrap-credentials` reaches no extension's state, so the envelope opens
// only while the key that sealed it is configured (secrets.ExtensionKey).
func (d Deps) SealKey(ctx context.Context, ref string, plaintext []byte) ([]byte, error) {
	if d.run == nil || d.run.sealer == nil {
		return nil, ErrNoSealer
	}
	return d.run.sealer.Seal(ctx, secrets.ExtensionKey(ref), plaintext)
}

// OpenKey opens what SealKey sealed for the same ref, and nothing else: an
// envelope of another ref, or of another purpose (an extension's secret, a
// credential, the send-hash root), does not open, and says so
// (secrets.DoesNotOpen). Any other error, a key service not reached, says
// nothing about the envelope. A ref no key service would take is
// secrets.ErrBinding, and Deps that Run did not make have no sealer:
// ErrNoSealer.
func (d Deps) OpenKey(ctx context.Context, ref string, envelope []byte) ([]byte, error) {
	if d.run == nil || d.run.sealer == nil {
		return nil, ErrNoSealer
	}
	return d.run.sealer.Open(ctx, secrets.ExtensionKey(ref), envelope)
}

// OpenOAuthClient opens the credential of an OAuth client of the extension's
// own: the file the service manager handed the daemon under name, in
// Config.CredentialsDir, sealed for secrets.OAuthClient(ref). Nothing here
// seals one: whatever puts the file there does. ClientSecretLost tells a file
// that is missing or does not open, which asking again does not change, from
// a key service that could not be asked. A ref of the core's own clients
// (GoogleWebClientRef, MicrosoftWebClientRef) is ErrOAuthClientRef, whatever
// the file holds; one no key service would take is secrets.ErrBinding, and
// Deps that Run did not make have no sealer: ErrNoSealer.
func (d Deps) OpenOAuthClient(ctx context.Context, ref, name string) ([]byte, error) {
	if d.run == nil || d.run.sealer == nil {
		return nil, ErrNoSealer
	}
	if ref == GoogleWebClientRef || ref == MicrosoftWebClientRef {
		return nil, ErrOAuthClientRef
	}
	if err := secrets.OAuthClient(ref).Validate(); err != nil {
		return nil, err
	}
	return openClientSecret(ctx, d.run.sealer, d.Config.CredentialsDir, name, ref)
}

// State is the extension's own small durable state, kept in the daemon's
// database under name (1 to 64 of a-z, 0-9, '_' and '-'; ErrStateName
// otherwise), apart from every other extension's: what it must remember
// across restarts about the data it describes — where it read up to, what it
// still owes elsewhere — which a restore of the database takes back with
// that data, never ahead of it. A key is 1 to 256 bytes and a value a
// mebibyte at most. Deps that Run did not make have none: ErrNoState.
func (d Deps) State(name string) (StateStore, error) {
	if d.run == nil || d.run.service == nil {
		return nil, ErrNoState
	}
	if !validStateName(name) {
		return nil, ErrStateName
	}
	return extensionState{svc: d.run.service, name: name}, nil
}

// StateStore is an extension's own state (Deps.State).
type StateStore interface {
	// Get reads one value; false when the key holds none.
	Get(ctx context.Context, key string) (value []byte, ok bool, err error)
	// Keys lists the keys that begin with prefix, every one for "", sorted
	// by their bytes.
	Keys(ctx context.Context, prefix string) ([]string, error)
	// Write puts and deletes in one write transaction, the deletions first:
	// nothing at all when a key is out of bounds or a value larger than a
	// mebibyte.
	Write(ctx context.Context, put map[string][]byte, del []string) error
}

// validStateName reports whether name is 1 to 64 of a-z, 0-9, '_' and '-'.
func validStateName(name string) bool {
	if name == "" || len(name) > 64 {
		return false
	}
	for _, c := range name {
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '_' && c != '-' {
			return false
		}
	}
	return true
}

// extensionState is a StateStore over the service's extension state.
type extensionState struct {
	svc  *service.Service
	name string
}

func (e extensionState) Get(ctx context.Context, key string) ([]byte, bool, error) {
	return e.svc.ExtensionState(ctx, e.name, key)
}

func (e extensionState) Keys(ctx context.Context, prefix string) ([]string, error) {
	return e.svc.ExtensionStateKeys(ctx, e.name, prefix)
}

func (e extensionState) Write(ctx context.Context, put map[string][]byte, del []string) error {
	return e.svc.WriteExtensionState(ctx, e.name, put, del)
}

// extensionRun is the daemon's side of Deps.Go, of Deps.OpenSecret, SealKey,
// OpenKey and OpenOAuthClient, and of Deps.State: its sealer, its service,
// and the background work the extensions asked for.
type extensionRun struct {
	sealer  secrets.Sealer
	service *service.Service
	log     *slog.Logger

	mu      sync.Mutex
	closed  bool // the start has begun: Go drops what it is asked
	queued  []extensionWork
	running sync.WaitGroup
}

// extensionWork is one piece of background work an extension asked for.
type extensionWork struct {
	name string
	fn   func(context.Context)
}

func newExtensionRun(sealer secrets.Sealer, svc *service.Service, log *slog.Logger) *extensionRun {
	return &extensionRun{sealer: sealer, service: svc, log: log}
}

// ask queues fn until start, or drops it once the start has begun.
func (x *extensionRun) ask(name string, fn func(context.Context)) {
	x.mu.Lock()
	defer x.mu.Unlock()
	switch {
	case x.closed:
		x.log.Error("an extension asked for background work once the daemon had started; it never runs", "work", name)
	case fn == nil:
		x.log.Error("an extension asked for background work without a function; nothing runs", "work", name)
	default:
		x.queued = append(x.queued, extensionWork{name: name, fn: fn})
	}
}

// start runs every queued work on ctx, each in a goroutine of its own, and
// drops whatever is asked from then on.
func (x *extensionRun) start(ctx context.Context) {
	x.mu.Lock()
	defer x.mu.Unlock()
	if x.closed {
		return
	}
	x.closed = true
	for _, w := range x.queued {
		x.running.Add(1)
		go func() {
			defer x.running.Done()
			w.fn(ctx)
			x.log.Debug("an extension's background work returned", "work", w.name)
		}()
	}
	x.queued = nil
}

// wait drops the work a start that failed never ran, and whatever is asked
// from then on, and waits, without a bound, for the work that runs to
// return. The caller has ended its context first.
func (x *extensionRun) wait() {
	x.mu.Lock()
	x.closed = true
	x.queued = nil
	x.mu.Unlock()
	x.running.Wait()
}

// Router collects an extension's routes, in http.ServeMux's patterns. They
// are checked and mounted once every extension has run.
type Router struct{ routes []route }

// route is one pattern and its handler.
type route struct {
	pattern string
	handler http.Handler
}

// Handle adds a route.
func (r *Router) Handle(pattern string, handler http.Handler) {
	r.routes = append(r.routes, route{pattern: pattern, handler: handler})
}

// HandleFunc adds a route served by a function.
func (r *Router) HandleFunc(pattern string, handler func(http.ResponseWriter, *http.Request)) {
	var h http.Handler
	if handler != nil {
		h = http.HandlerFunc(handler)
	}
	// A nil function stays a nil handler, which the mux refuses.
	r.Handle(pattern, h)
}

// ErrRoute says an extension's route was refused, and the daemon did not
// start (see Extension).
var ErrRoute = errors.New("app: extension route refused")

// collect runs the extensions, in order, and returns the routes they added.
func collect(ctx context.Context, extensions []Extension, d Deps) ([]route, error) {
	var r Router
	for _, ext := range extensions {
		if err := ext(ctx, &r, d); err != nil {
			return nil, err
		}
	}
	return r.routes, nil
}

// mountExtensions mounts extra on mux, which holds the core's routes and not
// yet the console's catch-all, once each route has been admitted against
// every route the core can serve.
func mountExtensions(mux *http.ServeMux, extra []route) error {
	if len(extra) == 0 {
		return nil
	}
	core := everyCoreRoute()
	admitted := map[string]bool{}
	for _, rt := range extra {
		if err := admit(core, admitted, rt); err != nil {
			return err
		}
		if err := handle(mux, rt); err != nil {
			return err
		}
	}
	return nil
}

// consoleCatchAll is the console's pattern, the one route extensions are
// meant to take requests from.
const consoleCatchAll = "/"

// everyCoreRoute is a mux holding every route the core can serve, whatever
// this deployment switched on, and the console's catch-all, with handlers
// that are never called: what an extension's routes are judged against.
func everyCoreRoute() *http.ServeMux {
	mux := http.NewServeMux()
	never := http.NotFoundHandler()
	coreRoutes(mux, &api.Handler{AdminAPI: true}, never)
	mux.Handle(consoleCatchAll, never)
	return mux
}

// admit registers rt on core, which holds the core's routes and the ones
// already admitted, or says why it may not be mounted.
//
// A pattern with a host is refused outright (see Extension). A duplicate or a
// conflict is the mux's own refusal. A pattern that would take requests from
// a core route is one more specific than it: every request the pattern
// matches, the core route matched before, so one request the pattern matches
// is enough to tell, asked of the mux before and after the pattern is added.
func admit(core *http.ServeMux, admitted map[string]bool, rt route) error {
	_, host, path, parsed := split(rt.pattern)
	switch {
	case parsed && host != "":
		// It outranks every core route for that Host, which the mux never
		// calls a conflict and the sample below would not see.
		return fmt.Errorf("%w: %q: a route may not name a host; the core serves every host alike", ErrRoute, rt.pattern)
	case parsed && (path == "/" || path == "/{$}"):
		return fmt.Errorf("%w: %q: the root is the console's", ErrRoute, rt.pattern)
	}
	probe, probed := sample(rt.pattern)
	before := ""
	if probed {
		_, before = core.Handler(probe)
	}
	if err := handle(core, rt); err != nil {
		return err
	}
	if probed {
		_, after := core.Handler(probe)
		if after == rt.pattern && before != "" && before != consoleCatchAll && !admitted[before] {
			return fmt.Errorf("%w: %q would take requests the core route %q answers", ErrRoute, rt.pattern, before)
		}
	}
	admitted[rt.pattern] = true
	return nil
}

// handle registers rt on mux, and turns the mux's panic over a malformed,
// duplicate or conflicting pattern, or a nil handler, into an error.
func handle(mux *http.ServeMux, rt route) (err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("%w: %q: %v", ErrRoute, rt.pattern, p)
		}
	}()
	mux.Handle(rt.pattern, rt.handler)
	return nil
}

// split is a pattern's method, host and path, read as http.ServeMux reads
// them. It reports false for what is not a pattern, which the mux refuses on
// its own.
func split(pattern string) (method, host, path string, ok bool) {
	rest := pattern
	if i := strings.IndexAny(pattern, " \t"); i >= 0 {
		method, rest = pattern[:i], strings.TrimLeft(pattern[i+1:], " \t")
	}
	i := strings.IndexByte(rest, '/')
	if i < 0 {
		return "", "", "", false
	}
	return method, rest[:i], rest[i:], true
}

// probeSegment stands for a wildcard in a sample request: a value no core
// route spells out, so the request reaches the core route the wildcard
// overlaps rather than a literal one beside it.
const probeSegment = "extension-probe"

// sample is a request the pattern matches: its method (GET when it has none),
// its host, and its path with every wildcard filled in.
func sample(pattern string) (*http.Request, bool) {
	method, host, path, ok := split(pattern)
	if !ok {
		return nil, false
	}
	segments := strings.Split(path[1:], "/")
	for i, s := range segments {
		switch {
		case s == "{$}":
			segments[i] = ""
		case strings.HasPrefix(s, "{") && strings.HasSuffix(s, "}"):
			segments[i] = probeSegment
		}
	}
	if method == "" {
		method = http.MethodGet
	}
	u, err := url.ParseRequestURI("/" + strings.Join(segments, "/"))
	if err != nil {
		return nil, false
	}
	// Only routed, never served: the mux reads its method, host and path.
	return &http.Request{Method: method, Host: host, URL: u, Header: http.Header{}}, true
}
