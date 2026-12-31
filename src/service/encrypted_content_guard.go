package service

import (
	"context"
	"errors"
	"fmt"
	"io"

	"go.uber.org/zap"

	"git.aegis-hq.xyz/coldforge/cloistr-blossom/internal/metrics"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/internal/storage"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/core"
)

// refuseServerEncrypted errors for a blob stored with server-side encryption,
// for operations that read the storage object directly: that object is
// ciphertext and must never be published as the blob's content. It fails
// closed when the blob's metadata cannot be read.
func refuseServerEncrypted(ctx context.Context, blobs core.BlobStorage, hash string) error {
	if blobs == nil {
		return fmt.Errorf("blob %s: metadata unavailable", hash)
	}
	desc, err := blobs.GetDescriptor(ctx, hash)
	if err != nil {
		if errors.Is(err, core.ErrBlobNotFound) {
			return err
		}
		// Unknown is not "not found".
		return fmt.Errorf("%w: %w", core.ErrBlobUnavailable, err)
	}
	if desc.EncryptionMode == core.EncryptionModeServer {
		return fmt.Errorf("blob %s: %w", hash, core.ErrBlobServerEncrypted)
	}
	return nil
}

// openRawObject opens a blob's storage object for callers that need the
// stored bytes themselves (torrent pieces, IPFS content, transcoder input).
// It refuses a server-encrypted blob, whose object is ciphertext, so the guard
// sits at the read rather than relying on each entry point to call it first.
// It fails with core.ErrBlobNotFound only when the file is not on record.
func openRawObject(ctx context.Context, blobs core.BlobStorage, store storage.StorageBackend, log *zap.Logger, hash string) (io.ReadCloser, error) {
	if err := refuseServerEncrypted(ctx, blobs, hash); err != nil {
		return nil, err
	}
	reader, err := store.Get(ctx, hash)
	if errors.Is(err, storage.ErrBlobNotFound) {
		_, recordErr := blobs.GetDescriptor(ctx, hash)
		return nil, objectMissing(log, hash, recordErr)
	}
	if err != nil {
		return nil, fmt.Errorf("blob %s: object store: %w: %w", hash, core.ErrBlobUnavailable, err)
	}
	return reader, nil
}

// objectMissing sorts out a file the object store does not have although its
// record was just read; recordErr is what reading the record once more gave. If
// the record is gone as well by now, the file was deleted meanwhile and is not
// found. If not, our storage is wrong (another bucket, one restored to an
// earlier day, a lost object), and that must never look like a deleted file: a
// client would tell its user that it is gone.
func objectMissing(log *zap.Logger, hash string, recordErr error) error {
	if recordErr != nil {
		return recordErr
	}
	metrics.ObjectsMissing.Inc()
	log.Error("file is on record but missing from object storage", zap.String("hash", hash))
	return fmt.Errorf("blob %s: on record but missing from object storage: %w", hash, core.ErrBlobUnavailable)
}
