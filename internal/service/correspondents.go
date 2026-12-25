package service

import (
	"context"

	"github.com/thehappieco/mailie/internal/auth"
)

// The people a mailbox writes to, for suggesting them to a person addressing
// a message. They are read from the index each time and kept nowhere else, so
// they go when it does: with the message, with the mailbox, or when sync is
// turned off. Nothing is logged about them, not even how many there are.

// Correspondents is whom a mailbox wrote to: the most recent first, each
// address once.
type Correspondents struct {
	Correspondents []Address `json:"correspondents"`
}

// Correspondents answers the people in To and Cc of a mailbox's sent messages,
// as its index holds them (store.Correspondents: the order, the names and the
// bounds). It is empty, not refused, where there is nothing to read them from:
// sync off, no Sent folder, nothing sent.
//
// It takes what reading the mailbox's messages takes, and a person signed in:
// the suggestions are for whoever is writing, so a key is refused whatever it
// holds. A paused mailbox answers from the index it kept.
func (s *Service) Correspondents(ctx context.Context, p Principal, accountID string) (Correspondents, error) {
	if err := refuseDelegated(p); err != nil {
		return Correspondents{}, err
	}
	if err := requireSession(p); err != nil {
		return Correspondents{}, err
	}
	a, err := s.authorizeAccount(ctx, p, auth.ScopeRead, accountID, needRead)
	if err != nil {
		return Correspondents{}, err
	}
	if s.store == nil {
		return Correspondents{Correspondents: []Address{}}, nil
	}
	people, err := s.store.Correspondents(ctx, a.ID)
	if err != nil {
		return Correspondents{}, E(CodeInternal, "reading the index failed", err)
	}
	return Correspondents{Correspondents: presentAddresses(people)}, nil
}
