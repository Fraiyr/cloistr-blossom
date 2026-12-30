package bud01

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"git.aegis-hq.xyz/coldforge/cloistr-blossom/internal/encryption"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/internal/storage"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/core"
)

// ErrBlobUndecryptable means the blob exists but this server cannot decrypt
// it: no master key is configured, or none of its keys opens the blob's DEK.
var ErrBlobUndecryptable = errors.New("blob exists but cannot be decrypted by this server")

// GetBlob returns a blob with its content loaded.
func GetBlob(
	ctx context.Context,
	services core.Services,
	hash string,
) (*core.Blob, error) {
	blob, err := services.Blob().GetFromHash(ctx, hash)
	if err != nil {
		if errors.Is(err, encryption.ErrKeyUnavailable) || errors.Is(err, encryption.ErrDecryptionFailed) {
			return nil, ErrBlobUndecryptable
		}
		return nil, classifyLookupError(err)
	}

	return blob, nil
}

// classifyLookupError returns core.ErrBlobNotFound only when the blob is
// known to be absent (no row, or the object store's own not-found). Every
// other failure wraps core.ErrBlobUnavailable: the server could not tell, and
// a client told "not found" would forget a file that still exists.
func classifyLookupError(err error) error {
	if errors.Is(err, core.ErrBlobNotFound) || errors.Is(err, sql.ErrNoRows) || errors.Is(err, storage.ErrBlobNotFound) {
		return core.ErrBlobNotFound
	}
	if errors.Is(err, core.ErrBlobUnavailable) {
		return err
	}
	return fmt.Errorf("%w: %w", core.ErrBlobUnavailable, err)
}
