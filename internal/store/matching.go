package store

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode"
)

// Searching for text. What a search costs is what senders wrote, not what was
// typed: FTS5 gathers every place that a word's beginning is in, in every
// mailbox, before it answers the first row, in memory it takes outside the Go
// heap, where GOMEMLIMIT does not see it. So one search at a time reads the
// index, for a few seconds at most, and the places are counted before any of
// them is gathered.

// Errors of a search for text.
var (
	// ErrBadMatch is search text the full-text index cannot take: too long, or
	// too many words.
	ErrBadMatch = errors.New("store: unusable search text")
	// ErrMatchTooLong is a search that took longer than one may keep the others
	// waiting.
	ErrMatchTooLong = errors.New("store: the search took too long")
)

// Search text limits. A person types a few words; a query past these is not
// a search, and a long MATCH expression is work for nothing.
const (
	MaxMatchRunes = 256
	MaxMatchTerms = 16
	// MaxMatchTokens is the most words the index makes of the ones typed, which
	// it also parts at every mark: an address is three or more, and a subject in
	// Hindi some two for each word.
	MaxMatchTokens = 64
)

// Bounds of one search, which only the tests change.
var (
	// maxMatching is how long one search reads the full-text index, and so how
	// long it keeps the next one waiting. An ordinary one takes milliseconds,
	// and what makes one slow is counted before it runs: this is for the rest.
	maxMatching = 10 * time.Second
	// maxPlaces is the most places gathered for the beginning of a word, at
	// some three bytes each: 50 MB. Two million ordinary messages have as many
	// for one letter.
	maxPlaces = 16 << 20
	// maxBegun is the most different words counted for the beginning of one. A
	// message may have thousands that no other has, each in one place.
	maxBegun = 1 << 18
	// maxRead is the most places read for the words typed, each as often as it
	// was typed: under a second, where they are looked for beside one another.
	maxRead = 32 << 20
)

// Match is the words of a search for text: the zero one is none.
type Match struct{ words []string }

// IsZero reports a search for no text, which matches everything.
func (m Match) IsZero() bool { return len(m.words) == 0 }

// MatchQuery reads the words a person typed. A row matches when its subject,
// its sender and its recipients have them all, the last one as the beginning
// of a word, so that a search narrows while it is typed.
//
// Words with no letter or digit are dropped; none left is the zero Match (no
// text filter). Text past MaxMatchRunes or MaxMatchTerms words is ErrBadMatch
// rather than cut: a search that silently ignored part of what was asked
// for would show more than asked.
func MatchQuery(input string) (Match, error) {
	if n := len([]rune(input)); n > MaxMatchRunes {
		return Match{}, fmt.Errorf("%w: %d characters, at most %d", ErrBadMatch, n, MaxMatchRunes)
	}
	clean := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return ' '
		}
		return r
	}, input)
	words := slices.DeleteFunc(strings.Fields(clean), func(word string) bool {
		return strings.IndexFunc(word, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsNumber(r) }) < 0
	})
	if len(words) > MaxMatchTerms {
		return Match{}, fmt.Errorf("%w: %d words, at most %d", ErrBadMatch, len(words), MaxMatchTerms)
	}
	return Match{words}, nil
}

// expression is what FTS5 is asked for m, over the three indexed columns,
// meaning only "these words": every word is quoted, so nothing typed can be an
// operator (AND, OR, NOT, NEAR, a column filter, ^, *, parentheses). The last
// one is a beginning, but for one that begins more words than maxBegun, or
// words in more than maxPlaces places: that one is matched whole.
func (s *Store) expression(ctx context.Context, m Match) (string, error) {
	few, err := s.beginsFew(ctx, m)
	if err != nil {
		return "", err
	}
	terms := make([]string, len(m.words))
	for i, word := range m.words {
		terms[i] = `"` + strings.ReplaceAll(word, `"`, `""`) + `"`
	}
	if few {
		terms[len(terms)-1] += "*"
	}
	return "{subject from_text to_text} : (" + strings.Join(terms, " ") + ")", nil
}

// typedTables are the tables of its own that the connection of beginsFew has,
// in memory alone: what was typed, as the index's own tokenizer reads it, and
// the index's words with how many places each is in, which FTS5 counts without
// gathering them.
var typedTables = []string{
	`CREATE VIRTUAL TABLE IF NOT EXISTS temp.typed USING fts5(words, tokenize='unicode61 remove_diacritics 2')`,
	`CREATE VIRTUAL TABLE IF NOT EXISTS temp.typed_words USING fts5vocab(temp, typed, instance)`,
	`CREATE VIRTUAL TABLE IF NOT EXISTS temp.index_words USING fts5vocab(main, messages_fts, row)`,
	`DELETE FROM temp.typed`,
}

// beginsFew reports whether the words that begin as m's last one does are few,
// and in few enough places, to gather them. Words typed that are in too many
// places to read are ErrMatchTooLong, before any of them is read.
func (s *Store) beginsFew(ctx context.Context, m Match) (few bool, err error) {
	conn, err := s.words.Conn(ctx)
	if err != nil {
		return false, fmt.Errorf("store: count a search's words: %w", err)
	}
	defer func() { err = errors.Join(err, conn.Close()) }()
	for _, statement := range typedTables {
		if _, err := conn.ExecContext(ctx, statement); err != nil {
			return false, fmt.Errorf("store: count a search's words: %w", err)
		}
	}
	if _, err := conn.ExecContext(ctx, `INSERT INTO temp.typed(words) VALUES (?)`, strings.Join(m.words, " ")); err != nil {
		return false, fmt.Errorf("store: count a search's words: %w", err)
	}
	var tokens int
	var last string
	if err := conn.QueryRowContext(ctx, `SELECT count(*), coalesce((SELECT term FROM temp.typed_words
		ORDER BY offset DESC LIMIT 1), '') FROM temp.typed_words`).Scan(&tokens, &last); err != nil {
		return false, fmt.Errorf("store: count a search's words: %w", err)
	}
	if tokens > MaxMatchTokens {
		return false, fmt.Errorf("%w: %d words between marks, at most %d", ErrBadMatch, tokens, MaxMatchTokens)
	}
	if last == "" {
		return true, nil // nothing the index would look for
	}
	var read int
	if err := conn.QueryRowContext(ctx, `SELECT coalesce(sum(n * (SELECT cnt FROM temp.index_words WHERE term = t.term)), 0)
		FROM (SELECT term, count(*) AS n FROM temp.typed_words GROUP BY term) AS t`).Scan(&read); err != nil {
		return false, fmt.Errorf("store: count a search's words: %w", err)
	}
	if read > maxRead {
		return false, ErrMatchTooLong
	}
	rows, err := conn.QueryContext(ctx, `SELECT cnt FROM temp.index_words WHERE term >= ?1 AND term < ?1 || char(0x10ffff)`, last)
	if err != nil {
		return false, fmt.Errorf("store: count a search's words: %w", err)
	}
	defer func() { err = errors.Join(err, rows.Close()) }()
	words, places := 0, 0
	for rows.Next() {
		var n int
		if err := rows.Scan(&n); err != nil {
			return false, fmt.Errorf("store: count a search's words: %w", err)
		}
		words++
		if places += n; places > maxPlaces || words > maxBegun {
			return false, nil
		}
	}
	return true, rows.Err()
}

// matching is held by the one search that is reading the full-text index, in
// the whole process, so that what one gathers is not multiplied by how many
// people search at once.
var matching = make(chan struct{}, 1)

// takeMatching waits for the full-text index for as long as ctx lives, and
// returns what gives it back.
func takeMatching(ctx context.Context) (giveBack func(), err error) {
	select {
	case matching <- struct{}{}:
		return func() { <-matching }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}
