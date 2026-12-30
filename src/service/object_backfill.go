package service

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"git.aegis-hq.xyz/coldforge/cloistr-blossom/db"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/internal/encryption"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/internal/storage"
)

// ObjectBackfillReport counts what BackfillObjects found and did. It holds
// no hashes or owners, so it can be printed or logged as it is.
type ObjectBackfillReport struct {
	Total int // rows in the blobs table
	// Present: the object store already has the file. Never written.
	Present int
	// PresentDiffers: of Present, the object's bytes differ from the
	// database copy. Reported only; neither copy is changed.
	PresentDiffers int
	// Empty: the database holds no bytes for the row, so there is nothing
	// to copy from.
	Empty int
	// SourceMismatch: the database bytes do not hash to the row's hash (for
	// server-side encryption, after decrypting). Not copied.
	SourceMismatch int
	// CannotVerify: server-encrypted, but no configured key opens it. Not
	// copied.
	CannotVerify int
	// WouldCopy: missing from the object store and verified (dry run).
	WouldCopy int
	// Copied: written and read back identical.
	Copied int
	// CopyMismatch: written, but the read-back differs. The object is left
	// in place for inspection; the database copy is untouched.
	CopyMismatch int
	// Errors: a lookup or write failed; the row was skipped. Run again.
	Errors []string
}

// Clean reports whether nothing needs attention.
func (r *ObjectBackfillReport) Clean() bool {
	return r.PresentDiffers == 0 && r.SourceMismatch == 0 && r.CannotVerify == 0 &&
		r.CopyMismatch == 0 && len(r.Errors) == 0
}

func sha256Hex(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// scrub removes the hash from an error message, so the report names no file.
func scrub(err error, hash string) string {
	return strings.ReplaceAll(err.Error(), hash, "<file>")
}

// BackfillObjects copies into the object store every file whose bytes exist
// only in the database's blobs table. It only ever adds: an object that is
// already there is never written, and nothing is deleted or changed in the
// database. Before copying, the database bytes are checked against the row's
// hash (decrypted first for server-side encryption, whose stored bytes are
// ciphertext, as Save writes them); after copying, the object is read back
// and compared with what was written. Running it again copies nothing that a
// previous run copied. Without apply it only counts.
//
// With apply, each row is held from before it is read until its copy has been
// read back, so nobody can delete the file and upload it again in between: the
// new upload has its own key, and this would write the old ciphertext over it.
// It is safe beside running servers only once they all hold the hash while
// they remove an object (removeObject).
func BackfillObjects(ctx context.Context, database *sql.DB, store storage.StorageBackend, enc *encryption.Encryptor, apply bool) (*ObjectBackfillReport, error) {
	report := &ObjectBackfillReport{}

	rows, err := database.QueryContext(ctx, `SELECT hash FROM blobs ORDER BY hash`)
	if err != nil {
		return report, fmt.Errorf("list blobs: %w", err)
	}
	var hashes []string
	for rows.Next() {
		var h string
		if err := rows.Scan(&h); err != nil {
			rows.Close()
			return report, fmt.Errorf("list blobs: %w", err)
		}
		hashes = append(hashes, h)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return report, fmt.Errorf("list blobs: %w", err)
	}
	report.Total = len(hashes)

	// One row's bytes in memory at a time.
	for _, hash := range hashes {
		if err := ctx.Err(); err != nil {
			return report, err
		}
		backfillOne(ctx, database, store, enc, apply, hash, report)
	}
	return report, nil
}

// backfillFileTimeout bounds one file, so that an object store that hangs never
// holds its row (and an owner's delete) for long. The file is counted as an
// error; run again.
var backfillFileTimeout = time.Minute

// rowReader is a database or a transaction.
type rowReader interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func backfillOne(ctx context.Context, database *sql.DB, store storage.StorageBackend, enc *encryption.Encryptor, apply bool, hash string, report *ObjectBackfillReport) {
	ctx, cancel := context.WithTimeout(ctx, backfillFileTimeout)
	defer cancel()
	var from rowReader = database
	if apply {
		tx, err := database.BeginTx(ctx, nil)
		if err != nil {
			report.Errors = append(report.Errors, "hold row: "+scrub(err, hash))
			return
		}
		// Never committed: the row's no-op update is only the lock, the same
		// one an owner's delete takes first.
		defer tx.Rollback()
		held, err := db.New(tx).LockBlobRow(ctx, hash)
		if err != nil {
			report.Errors = append(report.Errors, "hold row: "+scrub(err, hash))
			return
		}
		if held == 0 {
			return // deleted since the listing: nothing to do
		}
		from = tx
	}
	var (
		data       []byte
		mode       string
		dek, nonce sql.NullString
	)
	err := from.QueryRowContext(ctx,
		`SELECT blob, encryption_mode, encrypted_dek, encryption_nonce FROM blobs WHERE hash = $1`, hash,
	).Scan(&data, &mode, &dek, &nonce)
	if errors.Is(err, sql.ErrNoRows) {
		return // deleted since the listing: nothing to do
	}
	if err != nil {
		report.Errors = append(report.Errors, "read row: "+scrub(err, hash))
		return
	}

	exists, err := store.Exists(ctx, hash)
	if err != nil {
		report.Errors = append(report.Errors, "check object: "+scrub(err, hash))
		return
	}
	if exists {
		report.Present++
		if len(data) > 0 {
			same, err := objectEquals(ctx, store, hash, data)
			if err != nil {
				report.Errors = append(report.Errors, "read object: "+scrub(err, hash))
			} else if !same {
				report.PresentDiffers++
			}
		}
		return
	}

	if len(data) == 0 {
		report.Empty++
		return
	}

	plain := data
	if mode == "server" {
		if enc == nil {
			report.CannotVerify++
			return
		}
		plain, err = enc.Decrypt(&encryption.EncryptedBlob{
			Ciphertext:     data,
			EncryptedDEK:   dek.String,
			Nonce:          nonce.String,
			EncryptionMode: encryption.ModeServer,
		})
		if err != nil {
			report.CannotVerify++
			return
		}
	}
	if sha256Hex(plain) != hash {
		report.SourceMismatch++
		return
	}

	if !apply {
		report.WouldCopy++
		return
	}

	if err := store.Put(ctx, hash, bytes.NewReader(data), int64(len(data))); err != nil {
		report.Errors = append(report.Errors, "write object: "+scrub(err, hash))
		return
	}
	same, err := objectEquals(ctx, store, hash, data)
	if err != nil {
		report.Errors = append(report.Errors, "read back: "+scrub(err, hash))
		return
	}
	if !same {
		report.CopyMismatch++
		return
	}
	report.Copied++
}

// objectEquals reports whether the stored object is exactly want.
func objectEquals(ctx context.Context, store storage.StorageBackend, hash string, want []byte) (bool, error) {
	r, err := store.Get(ctx, hash)
	if err != nil {
		return false, err
	}
	defer r.Close()
	got, err := io.ReadAll(r)
	if err != nil {
		return false, err
	}
	return sha256Hex(got) == sha256Hex(want), nil
}
