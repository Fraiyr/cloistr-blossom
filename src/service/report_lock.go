package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"go.uber.org/zap"

	"git.aegis-hq.xyz/coldforge/cloistr-blossom/db"
)

// reportLockWait is how long a csam report waits for a removal of the same file
// to end. Then it is taken without the lock and marked to be looked at again.
var reportLockWait = 5 * time.Second

// lookAgain is added to the details of such a report, for the moderator.
const lookAgain = "[Server note: the file was being deleted when this report came. Look at the report again in an hour, and ask for a storage hold today.]"

// reportLocker is the blob storage as far as a csam report needs it.
type reportLocker interface {
	withReportLock(ctx context.Context, hash string, file func(q *db.Queries, known *db.GetStoredBlobMetaRow, unlocked bool) error) error
}

// withReportLock runs file, which stores a csam report or moves one into that
// category, while nobody can remove the file: a report and a removal of the same
// file come one after the other, never side by side.
//
// When the record is gone but the bytes are not, the record is put back from
// what the removal noted, as deleted by its uploader and held for the report.
// That is the state a report before the delete would have led to, and everything
// after it works the same: nobody is served the file, deciding the report keeps
// it or carries the delete out.
//
// When the bytes went in that very moment, what the removal noted stays on the
// list instead, for as long as the report holds: storage has an old version for
// some days, and without the key nobody could open it. A removal that ended
// before any report has left nothing behind, and that stays so.
//
// The report matters more than the lock: when that cannot be had in time, file
// runs without it and is told so.
func (r *blobService) withReportLock(ctx context.Context, hash string, file func(q *db.Queries, known *db.GetStoredBlobMetaRow, unlocked bool) error) error {
	// Read before waiting: a removal that ends forgets what it noted.
	known, err := r.knownFile(ctx, hash)
	if err != nil {
		r.log.Error("could not look up a reported file", zap.Error(err))
	}
	tx, err := r.lockForReport(ctx, hash, known)
	if err != nil {
		r.log.Error("a csam report is stored without the lock on its file", zap.Error(err))
		return file(r.queries, known, true)
	}
	defer tx.Rollback()
	if err := file(r.queries.WithTx(tx), known, false); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}

// knownFile is the record of a file, or what its removal noted of it; nil when
// neither is there.
func (r *blobService) knownFile(ctx context.Context, hash string) (*db.GetStoredBlobMetaRow, error) {
	record, err := recordOf(ctx, r.queries, hash)
	if err != nil || record != nil {
		return record, err
	}
	note, err := r.queries.GetRemovedRecord(ctx, hash)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &db.GetStoredBlobMetaRow{
		Hash: hash, Pubkey: note.UploaderPubkey.String, Created: note.UploadedAt.Int64,
		Size: note.BlobSize.Int64, Type: note.BlobType.String,
		EncryptionMode: note.EncryptionMode.String, EncryptedDek: note.EncryptedDek,
		EncryptionNonce: note.EncryptionNonce, OriginalSize: note.OriginalSize,
	}, nil
}

// lockForReport begins a transaction that holds the hash, with the record put
// back if the bytes are still there.
func (r *blobService) lockForReport(ctx context.Context, hash string, known *db.GetStoredBlobMetaRow) (_ *sql.Tx, err error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin: %w", err)
	}
	defer func() {
		if err != nil {
			_ = tx.Rollback()
		}
	}()
	q := r.queries.WithTx(tx)
	waitCtx, cancel := context.WithTimeout(ctx, reportLockWait)
	defer cancel()
	for try := 0; ; try++ {
		rows, err := q.LockBlobRow(waitCtx, hash)
		if err != nil {
			return nil, fmt.Errorf("lock record: %w", err)
		}
		if rows > 0 {
			return tx, nil
		}
		// No record: hold the hash the way a removal does (see takeAway).
		rows, err = q.InsertBlob(waitCtx, db.InsertBlobParams{Hash: hash, Blob: []byte{}, EncryptionMode: "none"})
		if err != nil {
			return nil, fmt.Errorf("hold hash: %w", err)
		}
		if rows > 0 {
			break
		}
		if try == 3 { // stored and removed again between the two, every time
			return nil, errors.New("the record comes and goes")
		}
	}
	if err := q.DropHeldHash(ctx, hash); err != nil {
		return nil, fmt.Errorf("let go of hash: %w", err)
	}
	back, err := r.putRecordBack(waitCtx, q, hash)
	if err != nil {
		return nil, err
	}
	if !back && known != nil {
		if err := noteRemoval(ctx, q, hash, known); err != nil {
			return nil, err
		}
	}
	return tx, nil
}

// putRecordBack undoes a delete whose bytes are still there; see withReportLock.
func (r *blobService) putRecordBack(ctx context.Context, q *db.Queries, hash string) (bool, error) {
	if r.storage == nil {
		return false, nil
	}
	note, err := q.GetRemovedRecord(ctx, hash)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read removed record: %w", err)
	}
	stored, err := r.storage.Exists(ctx, hash)
	if err != nil {
		return false, fmt.Errorf("look in the store: %w", err)
	}
	if !stored {
		return false, nil
	}
	if _, err := q.InsertBlob(ctx, db.InsertBlobParams{
		Pubkey:          note.UploaderPubkey.String,
		Hash:            hash,
		Type:            note.BlobType.String,
		Size:            note.BlobSize.Int64,
		Blob:            []byte{},
		Created:         note.UploadedAt.Int64,
		EncryptionMode:  note.EncryptionMode.String,
		EncryptedDek:    note.EncryptedDek,
		EncryptionNonce: note.EncryptionNonce,
		OriginalSize:    note.OriginalSize,
		RefCount:        1,
	}); err != nil {
		return false, fmt.Errorf("put record back: %w", err)
	}
	if err := q.InsertHiddenReference(ctx, db.InsertHiddenReferenceParams{
		Pubkey: note.UploaderPubkey.String, Hash: hash, Created: note.UploadedAt.Int64,
		DeletedAt: sql.NullInt64{Int64: note.Since, Valid: true},
	}); err != nil {
		return false, fmt.Errorf("put owner back: %w", err)
	}
	if err := q.CancelObjectRemoval(ctx, hash); err != nil {
		return false, fmt.Errorf("cancel removal: %w", err)
	}
	return true, nil
}
