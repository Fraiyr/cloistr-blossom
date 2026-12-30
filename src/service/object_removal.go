package service

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"git.aegis-hq.xyz/coldforge/cloistr-blossom/db"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/internal/storage"
)

const objectRemovalTimeout = 20 * time.Second

// derivedKinds are the key prefixes of everything stored that was made from a
// file: converted video and subtitles, all under the original's hash.
var derivedKinds = []string{"hls", "dash", "subtitles"}

// removeObject removes a file's bytes, and everything made from them, after
// its record is gone. Every delete path ends here.
//
// It holds the hash while it does so: an insert that is never committed makes
// a new upload of the same bytes wait. When the hash cannot be taken, someone
// has already stored the bytes again; the object is theirs and stays. Without
// this a late delete removed the object of a newer upload.
//
// It finishes even when the caller's request has ended: the record is already
// gone, so nobody would come back for the object.
func removeObject(ctx context.Context, database *sql.DB, queries *db.Queries, store storage.StorageBackend, hash string) error {
	if store == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), objectRemovalTimeout)
	defer cancel()
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	defer tx.Rollback() // never committed: the insert is only the lock
	rows, err := queries.WithTx(tx).InsertBlob(ctx, db.InsertBlobParams{Hash: hash, Blob: []byte{}, EncryptionMode: "none"})
	if err != nil {
		return fmt.Errorf("hold hash: %w", err)
	}
	if rows == 0 {
		return nil
	}
	if err := store.Delete(ctx, hash); err != nil {
		return err
	}
	if parts, ok := store.(storage.PrefixDeleter); ok && len(hash) == 64 {
		for _, kind := range derivedKinds {
			if err := parts.DeletePrefix(ctx, kind+"/"+hash+"/"); err != nil {
				return err
			}
		}
	}
	return nil
}
