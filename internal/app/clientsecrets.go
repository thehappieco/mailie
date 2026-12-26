package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/thehappieco/mailie/internal/config"
	"github.com/thehappieco/mailie/internal/secrets"
)

// The names the core's own OAuth clients are sealed under
// (secrets.OAuthClient): an envelope's binding, so whatever seals one uses
// them too, and one put in the other client's file does not open there.
const (
	// GoogleWebClientRef is the client of MAIL_GOOGLE_WEB_CLIENT_ID.
	GoogleWebClientRef = "google/web"
	// MicrosoftWebClientRef is the client of MAIL_MICROSOFT_WEB_CLIENT_ID.
	MicrosoftWebClientRef = "microsoft/web"
)

// ErrNoEnvelope is a client's sealed secret whose file the daemon was not
// handed, or that is not one: no CREDENTIALS_DIRECTORY, no such file in it,
// one that cannot be read, that is not a regular file, or that is larger than
// any envelope. A service manager copies the files at the daemon's start, so
// nothing changes before the next one.
var ErrNoEnvelope = errors.New("app: the sealed client secret's file is missing, or is not one")

// ErrOAuthClientRef is an extension asking for one of the core's own clients
// (Deps.OpenOAuthClient).
var ErrOAuthClientRef = errors.New("app: that OAuth client is the core's own; an extension opens only its own clients' secrets")

// maxClientEnvelope bounds a client's sealed secret as read: a client's
// secret is a few dozen bytes, and an envelope adds a few hundred.
const maxClientEnvelope = 4 << 10

// ClientSecretLost reports whether err, from opening a client's sealed
// secret, says that asking again changes nothing until the file is replaced
// and the daemon started again: the file is missing or is not one, or its
// envelope does not open (secrets.DoesNotOpen). Any other error, a key
// service that refused or was not reached, says nothing of the envelope, and
// it is worth trying again.
func ClientSecretLost(err error) bool {
	return errors.Is(err, ErrNoEnvelope) || secrets.DoesNotOpen(err)
}

// openClientSecret opens the client secret sealed for ref in the file name of
// dir, the directory the service manager handed the daemon. Its errors name
// the file and never what it holds.
func openClientSecret(ctx context.Context, sealer secrets.Sealer, dir, name, ref string) ([]byte, error) {
	envelope, err := readCredentialFile(dir, name)
	if err != nil {
		return nil, err
	}
	secret, err := sealer.Open(ctx, secrets.OAuthClient(ref), envelope)
	if err != nil {
		return nil, fmt.Errorf("app: the sealed client secret %s: %w", name, err)
	}
	return secret, nil
}

// readCredentialFile reads the file name of dir, whole, through an os.Root:
// no name and no link reaches outside the directory. Every refusal is
// ErrNoEnvelope.
func readCredentialFile(dir, name string) ([]byte, error) {
	if !config.ValidCredentialName(name) {
		return nil, fmt.Errorf("%w: its name is not one", ErrNoEnvelope)
	}
	if dir == "" {
		return nil, fmt.Errorf("%w: %s: CREDENTIALS_DIRECTORY is not set", ErrNoEnvelope, name)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("%w: %s: %w", ErrNoEnvelope, name, err)
	}
	//nolint:errcheck // read only: nothing is lost
	defer root.Close()
	// Judged before it is opened: opening a fifo would wait for its writer.
	info, err := root.Lstat(name)
	if err != nil {
		return nil, fmt.Errorf("%w: %s: %w", ErrNoEnvelope, name, err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%w: %s is not a regular file", ErrNoEnvelope, name)
	}
	f, err := root.Open(name)
	if err != nil {
		return nil, fmt.Errorf("%w: %s: %w", ErrNoEnvelope, name, err)
	}
	//nolint:errcheck // read only: nothing is lost
	defer f.Close()
	envelope, err := io.ReadAll(io.LimitReader(f, maxClientEnvelope+1))
	if err != nil {
		return nil, fmt.Errorf("%w: %s: %w", ErrNoEnvelope, name, err)
	}
	if len(envelope) > maxClientEnvelope {
		return nil, fmt.Errorf("%w: %s is larger than %d bytes", ErrNoEnvelope, name, maxClientEnvelope)
	}
	return envelope, nil
}
