package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"
)

// SentRecipientsQuery is what Correspondents reads, for the test of the index
// that serves it.
var SentRecipientsQuery = sentRecipientsQuery

// MostCopies is how many rows are kept as copies of one message.
const MostCopies = mostCopies

// BoundSearches has a search gather at most places, and take at most long,
// until the test ends.
func BoundSearches(t testing.TB, places int, long time.Duration) {
	p, l := maxPlaces, maxMatching
	maxPlaces, maxMatching = places, long
	t.Cleanup(func() { maxPlaces, maxMatching = p, l })
}

// BoundWords has a search count at most begun words for the beginning of one,
// and read at most read places for the ones typed, until the test ends.
func BoundWords(t testing.TB, begun, read int) {
	b, r := maxBegun, maxRead
	maxBegun, maxRead = begun, read
	t.Cleanup(func() { maxBegun, maxRead = b, r })
}

// Expression is what a search for m asks FTS5 for, now.
func (s *Store) Expression(ctx context.Context, m Match) (string, error) { return s.expression(ctx, m) }

// FindsAMessage is what finds a message the index holds under another UID, by
// the index each is to be read through.
var FindsAMessage = map[string]string{
	claimByIDSQL:    "messages_reclaim (folder_id=? AND message_id=? AND internal_date=? AND size=? AND rowid>?)",
	claimByGroupSQL: "messages_group (account_id=? AND group_key=? AND rowid>?)",
	reclaimSQL:      "messages_reclaim (folder_id=? AND message_id=? AND internal_date=? AND size=?)",
}

// WritePrepares counts what the store's writer prepares, from
// WatchWritePrepares on, of the statements that write a table usage rule 1
// counts (messages, parts, folders, drafts), transaction by transaction.
// SQLite compiles the triggers a statement fires each time it prepares it,
// migration 0030's usage totals among them, so such a statement prepared
// again for every row of a batch compiles them again for every row.
type WritePrepares struct {
	mu sync.Mutex
	// inTx is how many times each one was prepared since the writer's
	// transaction began.
	inTx map[string]int
	// repeated is, for each one prepared more than once in a transaction,
	// the most times it was.
	repeated map[string]int
	total    int
}

// countedWrite is a statement that writes one of the tables rule 1 counts.
var countedWrite = regexp.MustCompile(`(?is)^\s*(?:INSERT(?:\s+OR\s+\w+)?\s+INTO|UPDATE|DELETE\s+FROM)\s+(?:messages|parts|folders|drafts)\b`)

// WatchWritePrepares puts in place of s's writer one on the same database,
// with the same pragmas, whose connection counts what it prepares. It
// implements no ExecerContext or QueryerContext, so database/sql prepares
// every statement it runs, a statement run once included: what SQLite
// compiles is what it prepares.
func WatchWritePrepares(t testing.TB, s *Store) *WritePrepares {
	t.Helper()
	watch := &WritePrepares{inTx: map[string]int{}, repeated: map[string]int{}}
	w := sql.OpenDB(watchedConnector{driver: s.w.Driver(), name: dsn(s.path, true), watch: watch})
	w.SetMaxOpenConns(1)
	w.SetMaxIdleConns(1)
	w.SetConnMaxLifetime(0)
	if err := w.PingContext(context.Background()); err != nil {
		t.Fatalf("store: connect the watched writer: %v", err)
	}
	if err := s.w.Close(); err != nil {
		t.Fatalf("store: close the writer: %v", err)
	}
	s.w = w
	return watch
}

// Repeated is every statement that writes a counted table and was prepared
// more than once in one transaction, by its first line, with the most times
// it was.
func (w *WritePrepares) Repeated() map[string]int {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := make(map[string]int, len(w.repeated))
	for query, n := range w.repeated {
		first, _, _ := strings.Cut(strings.TrimSpace(query), "\n")
		out[first] = max(out[first], n)
	}
	return out
}

// Total is how many statements that write a counted table were prepared.
func (w *WritePrepares) Total() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.total
}

func (w *WritePrepares) began() {
	w.mu.Lock()
	defer w.mu.Unlock()
	clear(w.inTx)
}

func (w *WritePrepares) prepared(query string) {
	if !countedWrite.MatchString(query) {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.total++
	w.inTx[query]++
	if n := w.inTx[query]; n > 1 {
		w.repeated[query] = max(w.repeated[query], n)
	}
}

type watchedConnector struct {
	driver driver.Driver
	name   string
	watch  *WritePrepares
}

func (c watchedConnector) Connect(context.Context) (driver.Conn, error) {
	conn, err := c.driver.Open(c.name)
	if err != nil {
		return nil, err
	}
	return watchedConn{Conn: conn, watch: c.watch}, nil
}

func (c watchedConnector) Driver() driver.Driver { return c.driver }

// watchedConn is the driver's connection with only Prepare, PrepareContext,
// Begin and BeginTx: database/sql runs every statement through a prepare.
type watchedConn struct {
	driver.Conn
	watch *WritePrepares
}

func (c watchedConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	c.watch.prepared(query)
	if pc, ok := c.Conn.(driver.ConnPrepareContext); ok {
		return pc.PrepareContext(ctx, query)
	}
	return c.Prepare(query)
}

func (c watchedConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	c.watch.began()
	if bc, ok := c.Conn.(driver.ConnBeginTx); ok {
		return bc.BeginTx(ctx, opts)
	}
	//nolint:staticcheck // the driver's own fallback, for a connection without BeginTx
	return c.Conn.Begin()
}

// WatchMatches puts in place of s's readers as many on the same database, with
// the same pragmas, which call during each time one of them is about to read
// the full-text index, on the goroutine of whoever searches: for as long as it
// takes, that search is under way.
func WatchMatches(t testing.TB, s *Store, during func()) {
	t.Helper()
	r := sql.OpenDB(matchConnector{driver: s.r.Driver(), name: dsn(s.path, false), during: during})
	r.SetMaxOpenConns(defaultReadConns)
	r.SetMaxIdleConns(defaultReadConns)
	r.SetConnMaxLifetime(0)
	if err := r.PingContext(context.Background()); err != nil {
		t.Fatalf("store: connect the watched readers: %v", err)
	}
	if err := s.r.Close(); err != nil {
		t.Fatalf("store: close the readers: %v", err)
	}
	s.r = r
}

type matchConnector struct {
	driver driver.Driver
	name   string
	during func()
}

func (c matchConnector) Connect(context.Context) (driver.Conn, error) {
	conn, err := c.driver.Open(c.name)
	if err != nil {
		return nil, err
	}
	return matchConn{Conn: conn, during: c.during}, nil
}

func (c matchConnector) Driver() driver.Driver { return c.driver }

// matchConn is the driver's connection with only Prepare: database/sql runs
// every query through one.
type matchConn struct {
	driver.Conn
	during func()
}

func (c matchConn) Prepare(query string) (driver.Stmt, error) {
	stmt, err := c.Conn.Prepare(query)
	if err != nil || !strings.Contains(query, "messages_fts MATCH") {
		return stmt, err
	}
	return matchStmt{Stmt: stmt, during: c.during}, nil
}

type matchStmt struct {
	driver.Stmt
	during func()
}

func (s matchStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	s.during()
	return s.Stmt.(driver.StmtQueryContext).QueryContext(ctx, args)
}
