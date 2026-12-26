package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
)

// An extension's own state (migration 0022): a few keys and values an
// extension of the daemon keeps beside the data it describes, so a restore
// of the database takes it back with that data. Each extension has its own
// keys; what they mean is the extension's.

// Bounds of an extension's state, which the schema holds too.
const (
	// MaxExtensionName is the longest name of an extension, in bytes.
	MaxExtensionName = 64
	// MaxExtensionStateKey is the longest key, in bytes.
	MaxExtensionStateKey = 256
	// MaxExtensionStateValue is the largest value: a mebibyte.
	MaxExtensionStateValue = 1 << 20
)

// ErrExtensionState is an extension's name, a key or a value out of bounds:
// a name of 1 to 64 bytes, a key of 1 to 256, a value of a mebibyte at most.
var ErrExtensionState = errors.New("store: an extension's state is out of bounds")

func checkExtensionName(ext string) error {
	if len(ext) == 0 || len(ext) > MaxExtensionName {
		return fmt.Errorf("%w: an extension's name has 1 to %d bytes", ErrExtensionState, MaxExtensionName)
	}
	return nil
}

func checkExtensionKey(key string) error {
	if len(key) == 0 || len(key) > MaxExtensionStateKey {
		return fmt.Errorf("%w: a key has 1 to %d bytes", ErrExtensionState, MaxExtensionStateKey)
	}
	return nil
}

// ExtensionState reads one value of an extension's state; false when the key
// holds none.
func (s *Store) ExtensionState(ctx context.Context, ext, key string) ([]byte, bool, error) {
	if err := checkExtensionName(ext); err != nil {
		return nil, false, err
	}
	if err := checkExtensionKey(key); err != nil {
		return nil, false, err
	}
	var value []byte
	err := s.r.QueryRowContext(ctx, `SELECT value FROM extension_state WHERE extension = ? AND key = ?`, ext, key).
		Scan(&value)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return nil, false, nil
	case err != nil:
		return nil, false, fmt.Errorf("store: read the extension's state: %w", err)
	}
	if value == nil {
		value = []byte{}
	}
	return value, true, nil
}

// ExtensionStateKeys lists the keys of an extension's state that begin with
// prefix, every one for "", sorted by their bytes. It reads them by a range
// of the primary key, from prefix up to its byte successor (prefixEnd), so a
// listing costs what it lists, never every key of the extension: the keys
// compare by their bytes (BINARY), so the range holds exactly the keys that
// begin with prefix.
func (s *Store) ExtensionStateKeys(ctx context.Context, ext, prefix string) ([]string, error) {
	if err := checkExtensionName(ext); err != nil {
		return nil, err
	}
	query := `SELECT key FROM extension_state WHERE extension = ? AND key >= ?`
	args := []any{ext, prefix}
	if end, bounded := prefixEnd(prefix); bounded {
		query += ` AND key < ?`
		args = append(args, end)
	}
	rows, err := s.r.QueryContext(ctx, query+` ORDER BY key`, args...)
	if err != nil {
		return nil, fmt.Errorf("store: list the extension's state: %w", err)
	}
	//nolint:errcheck // read-only query
	defer func() { _ = rows.Close() }()
	var keys []string
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			return nil, fmt.Errorf("store: list the extension's state: %w", err)
		}
		keys = append(keys, key)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("store: list the extension's state: %w", err)
	}
	sort.Strings(keys)
	return keys, nil
}

// prefixEnd is the least string, by bytes, above every string that begins
// with prefix: prefix with its last byte below 0xFF raised by one and what
// follows it dropped. False when there is none (an empty prefix, or one of
// 0xFF bytes alone): every key from prefix on begins with it.
func prefixEnd(prefix string) (string, bool) {
	end := []byte(prefix)
	for i := len(end) - 1; i >= 0; i-- {
		if end[i] < 0xFF {
			end[i]++
			return string(end[:i+1]), true
		}
	}
	return "", false
}

// ExtensionPut is one value of an extension's state, for a write that also
// does something else (WriteExtensionPutsTx): Key of Extension holds Value, a
// nil one as an empty one.
type ExtensionPut struct {
	Extension, Key string
	Value          []byte
}

// checkExtensionPuts holds every value to the bounds of an extension's state
// (ErrExtensionState).
func checkExtensionPuts(puts []ExtensionPut) error {
	for _, p := range puts {
		if err := checkExtensionName(p.Extension); err != nil {
			return err
		}
		if err := checkExtensionKey(p.Key); err != nil {
			return err
		}
		if len(p.Value) > MaxExtensionStateValue {
			return fmt.Errorf("%w: a value holds a mebibyte at most", ErrExtensionState)
		}
	}
	return nil
}

// WriteExtensionPutsTx writes values of extensions' states inside tx, in
// their order, as written at now (Unix seconds): what an extension keeps
// beside something the core writes, there exactly when that is. One name, key
// or value out of bounds is ErrExtensionState with none of them written, and
// a caller that lets the error end its write keeps nothing of either.
func WriteExtensionPutsTx(ctx context.Context, tx *sql.Tx, puts []ExtensionPut, now int64) error {
	if err := checkExtensionPuts(puts); err != nil {
		return err
	}
	for _, p := range puts {
		value := p.Value
		if value == nil {
			value = []byte{}
		}
		// coalesce: an empty value is still a value, never NULL.
		if _, err := tx.ExecContext(ctx, `INSERT INTO extension_state(extension, key, value, updated_at)
			VALUES (?, ?, coalesce(?, x''), ?)
			ON CONFLICT(extension, key) DO UPDATE SET value = excluded.value, updated_at = excluded.updated_at`,
			p.Extension, p.Key, value, now); err != nil {
			return fmt.Errorf("store: write the extension's state: %w", err)
		}
	}
	return nil
}

// WriteExtensionState writes an extension's state in one transaction: every
// key of put holds its value, a nil value as an empty one, and every key of
// del holds none, the deletions first. Nothing is written when any name, key
// or value is out of bounds (ErrExtensionState).
func (s *Store) WriteExtensionState(ctx context.Context, ext string, put map[string][]byte, del []string) error {
	if err := checkExtensionName(ext); err != nil {
		return err
	}
	for _, key := range del {
		if err := checkExtensionKey(key); err != nil {
			return err
		}
	}
	puts := make([]ExtensionPut, 0, len(put))
	for key, value := range put {
		puts = append(puts, ExtensionPut{Extension: ext, Key: key, Value: value})
	}
	sort.Slice(puts, func(i, j int) bool { return puts[i].Key < puts[j].Key })
	// Before the write is opened: what could never be written does not wait
	// for the database's one writer.
	if err := checkExtensionPuts(puts); err != nil {
		return err
	}
	now := s.now().Unix()
	return s.Write(ctx, func(tx *sql.Tx) error {
		for _, key := range del {
			if _, err := tx.ExecContext(ctx, `DELETE FROM extension_state WHERE extension = ? AND key = ?`,
				ext, key); err != nil {
				return fmt.Errorf("store: write the extension's state: %w", err)
			}
		}
		return WriteExtensionPutsTx(ctx, tx, puts, now)
	})
}
