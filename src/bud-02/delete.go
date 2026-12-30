package bud02

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/core"
)

func DeleteBlob(
	ctx context.Context,
	services core.Services,
	pubkey string,
	hash string,
	authHash string,
) error {
	var (
		blobs = services.Blob()
		quota = services.Quota()
	)

	// Only the record is needed (for the size to credit). Reading the content
	// would make a blob whose bytes were already lost impossible to delete.
	blobDescriptor, err := blobs.GetDescriptor(ctx, hash)
	if errors.Is(err, core.ErrBlobNotFound) || errors.Is(err, sql.ErrNoRows) {
		return core.ErrBlobNotFound
	}
	if err != nil {
		// Unknown is not absent: a client told "not found" would drop the file.
		return unavailable(err)
	}

	// verify both hashes are the same
	if hash != authHash {
		return errors.New("unauthorized")
	}

	// Check if user has a reference to this blob (dedup-aware ownership)
	hasRef, err := blobs.HasReference(ctx, pubkey, hash)
	if err != nil {
		return unavailable(err)
	}
	if !hasRef {
		return errors.New("unauthorized")
	}

	blobSize := blobDescriptor.Size

	// Delete the user's reference to this blob
	// If this was the last reference, the actual blob is deleted
	// A nil error means this call removed the reference; a concurrent delete
	// that got there first gets ErrReferenceNotFound and credits nothing.
	_, err = blobs.DeleteReference(ctx, pubkey, hash)
	if errors.Is(err, core.ErrReferenceNotFound) {
		return core.ErrBlobNotFound
	}
	if err != nil {
		return unavailable(err)
	}

	// Decrement quota usage after successful delete
	if err := quota.DecrementUsage(ctx, pubkey, blobSize); err != nil {
		// Log but don't fail - the reference was deleted successfully
		// Usage will be corrected on next recalculation
	}

	return nil
}

// unavailable marks err as a failure to read or write the store, so the
// caller answers "try again" rather than "not found" or "bad request".
func unavailable(err error) error {
	if errors.Is(err, core.ErrBlobUnavailable) {
		return err
	}
	return fmt.Errorf("%w: %w", core.ErrBlobUnavailable, err)
}
