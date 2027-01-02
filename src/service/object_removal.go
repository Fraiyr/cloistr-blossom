package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"git.aegis-hq.xyz/coldforge/cloistr-blossom/db"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/internal/metrics"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/internal/storage"
)

const objectRemovalTimeout = 20 * time.Second

// derivedKinds are the key prefixes of everything stored that was made from a
// file: converted video and subtitles, all under the original's hash.
var derivedKinds = []string{"hls", "dash", "subtitles"}

// deleteRecord runs del, which deletes the record of hash and reports whether it
// did, and puts the file on the list of removals in the same transaction. From
// then on its bytes are removed sooner or later, whatever happens to this
// server or the store.
func deleteRecord(ctx context.Context, database *sql.DB, queries *db.Queries, hash string, del func(*db.Queries) (bool, error)) (bool, error) {
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("begin: %w", err)
	}
	defer tx.Rollback()
	q := queries.WithTx(tx)
	// Wait for a report being filed about this file before looking for reports:
	// a delete that waits inside its own statement would not see it.
	if _, err := q.LockBlobRow(ctx, hash); err != nil {
		return false, fmt.Errorf("lock record: %w", err)
	}
	record, err := recordOf(ctx, q, hash)
	if err != nil {
		return false, err
	}
	deleted, err := del(q)
	if err != nil || !deleted {
		return false, err
	}
	if err := noteRemoval(ctx, q, hash, record, false); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("commit: %w", err)
	}
	return true, nil
}

// removedRecord is what was known of a file when its record was deleted.
type removedRecord struct {
	db.GetStoredBlobMetaRow
	owners []noteOwner
}

// noteOwner is somebody who owned the file at that moment. The first uploader,
// named in the record, may have left long before.
type noteOwner struct {
	Pubkey  string `json:"pubkey"`
	Created int64  `json:"created"`
}

// recordOf reads the record of a file that is about to be deleted, and who owns
// it; nil when it has none.
func recordOf(ctx context.Context, q *db.Queries, hash string) (*removedRecord, error) {
	meta, err := q.GetStoredBlobMeta(ctx, hash)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("read record: %w", err)
	}
	rows, err := q.ListOwnersAtDelete(ctx, hash)
	if err != nil {
		return nil, fmt.Errorf("read owners: %w", err)
	}
	record := &removedRecord{GetStoredBlobMetaRow: meta}
	for _, row := range rows {
		record.owners = append(record.owners, noteOwner{Pubkey: row.Pubkey, Created: row.Created})
	}
	return record, nil
}

// notedRecord reads back what noteRemoval wrote; nil when nothing was noted.
func notedRecord(ctx context.Context, q *db.Queries, hash string) (record *removedRecord, since int64, err error) {
	note, err := q.GetRemovedRecord(ctx, hash)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, 0, nil
	}
	if err != nil {
		return nil, 0, fmt.Errorf("read removed record: %w", err)
	}
	record = &removedRecord{GetStoredBlobMetaRow: db.GetStoredBlobMetaRow{
		Hash: hash, Pubkey: note.UploaderPubkey.String, Created: note.UploadedAt.Int64,
		Size: note.BlobSize.Int64, Type: note.BlobType.String,
		EncryptionMode: note.EncryptionMode.String, EncryptedDek: note.EncryptedDek,
		EncryptionNonce: note.EncryptionNonce, OriginalSize: note.OriginalSize,
	}}
	if err := json.Unmarshal([]byte(note.Owners.String), &record.owners); err != nil {
		return nil, 0, fmt.Errorf("read noted owners: %w", err)
	}
	return record, note.Since, nil
}

// noteRemoval puts the file on the list of removals. record is what its record
// held, nil when it is not known; it goes with the removal (see withReportLock).
func noteRemoval(ctx context.Context, q *db.Queries, hash string, record *removedRecord, overdue bool) error {
	now := time.Now()
	if err := q.NoteObjectRemoval(ctx, db.NoteObjectRemovalParams{Hash: hash, Since: now.Unix(), Token: now.UnixNano(), Overdue: overdue}); err != nil {
		return fmt.Errorf("note object removal: %w", err)
	}
	if record == nil {
		return nil
	}
	owners, err := json.Marshal(record.owners)
	if err != nil {
		return fmt.Errorf("note owners: %w", err)
	}
	if err := q.NoteRemovedRecord(ctx, db.NoteRemovedRecordParams{
		Hash:            hash,
		UploaderPubkey:  sql.NullString{String: record.Pubkey, Valid: true},
		UploadedAt:      sql.NullInt64{Int64: record.Created, Valid: true},
		BlobSize:        sql.NullInt64{Int64: record.Size, Valid: true},
		BlobType:        sql.NullString{String: record.Type, Valid: true},
		EncryptionMode:  sql.NullString{String: record.EncryptionMode, Valid: true},
		EncryptedDek:    record.EncryptedDek,
		EncryptionNonce: record.EncryptionNonce,
		OriginalSize:    record.OriginalSize,
		Owners:          sql.NullString{String: string(owners), Valid: true},
	}); err != nil {
		return fmt.Errorf("note removed record: %w", err)
	}
	return nil
}

// removeObject removes a file's bytes, and everything made from them, after
// its record is gone. Every delete path ends here. When it fails, the file
// stays on the list of removals and the hourly pass tries again.
//
// It holds the hash while it does so: an insert that is never committed makes
// a new upload of the same bytes wait. When the hash cannot be taken, someone
// has already stored the bytes again; the object is theirs and stays. Without
// this a late delete removed the object of a newer upload.
//
// It never touches evidence: a report may have come after the delete, while
// the bytes were still there. overdue is for a delete that is carried out
// although its report is undecided, which only the operator can configure.
//
// It finishes even when the caller's request has ended: the record is already
// gone, so nobody would come back for the object.
func removeObject(ctx context.Context, database *sql.DB, queries *db.Queries, store storage.StorageBackend, hash string, overdue bool) error {
	if store == nil {
		return nil
	}
	ctx = context.WithoutCancel(ctx)
	token, err := queries.GetObjectRemovalToken(ctx, hash)
	listed := err == nil
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("read object removal: %w", err)
	}
	kept, err := takeAway(ctx, database, queries, store, hash, overdue)
	if err != nil {
		if !listed { // a failed save has no record whose delete listed it
			if noteErr := noteRemoval(ctx, queries, hash, nil, overdue); noteErr != nil {
				return errors.Join(err, noteErr)
			}
		}
		if failErr := queries.FailObjectRemoval(ctx, db.FailObjectRemovalParams{Hash: hash, LastError: sql.NullString{String: err.Error(), Valid: true}}); failErr != nil {
			return errors.Join(err, failErr)
		}
		return err
	}
	if listed && !kept {
		if err := queries.FinishObjectRemoval(ctx, db.FinishObjectRemovalParams{Hash: hash, Token: token}); err != nil {
			return fmt.Errorf("finish object removal: %w", err) // done again next hour
		}
	}
	return nil
}

// overdueEvidence is what an overdue removal must still leave alone: preserved
// evidence, and any csam report made since the removal was first tried. Only
// the undecided reports that made it overdue are passed over; a report that
// came later, while the store refused and the bytes were still there, is new
// evidence.
func overdueEvidence(ctx context.Context, q *db.Queries, hash string) (bool, error) {
	preserved, err := q.IsHashPreserved(ctx, hash)
	if err != nil || preserved {
		return preserved, err
	}
	since, err := q.GetObjectRemovalSince(ctx, hash)
	if errors.Is(err, sql.ErrNoRows) {
		since = time.Now().Unix()
	} else if err != nil {
		return false, fmt.Errorf("read object removal: %w", err)
	}
	reported, err := q.HasCSAMReportSince(ctx, db.HasCSAMReportSinceParams{BlobHash: hash, CreatedAt: since})
	if err != nil {
		return false, fmt.Errorf("check csam reports: %w", err)
	}
	return reported, nil
}

// takeAway does the removal itself. kept means it left evidence in place.
func takeAway(ctx context.Context, database *sql.DB, queries *db.Queries, store storage.StorageBackend, hash string, overdue bool) (kept bool, err error) {
	ctx, cancel := context.WithTimeout(ctx, objectRemovalTimeout)
	defer cancel()
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("begin: %w", err)
	}
	defer tx.Rollback() // never committed: the insert is only the lock
	q := queries.WithTx(tx)
	rows, err := q.InsertBlob(ctx, db.InsertBlobParams{Hash: hash, Blob: []byte{}, EncryptionMode: "none"})
	if err != nil {
		return false, fmt.Errorf("hold hash: %w", err)
	}
	if rows == 0 {
		return false, nil
	}
	evidence := false
	if overdue {
		evidence, err = overdueEvidence(ctx, q, hash)
	} else {
		evidence, err = isEvidence(ctx, q, hash)
	}
	if err != nil {
		return false, err
	}
	if evidence {
		return true, nil
	}
	if err := store.Delete(ctx, hash); err != nil {
		return false, err
	}
	if parts, ok := store.(storage.PrefixDeleter); ok && len(hash) == 64 {
		for _, kind := range derivedKinds {
			if err := parts.DeletePrefix(ctx, kind+"/"+hash+"/"); err != nil {
				return false, err
			}
		}
	}
	return false, nil
}

const (
	removalBatch = 500
	// maxRefusals failures in a row end a pass: with the store down, each one
	// can take its full time limit. Everything is on the list for the next.
	maxRefusals = 5
	// removalGrace leaves a delete that is being carried out right now alone.
	removalGrace = 5 * time.Minute
)

// retryObjectRemovals carries out what is still on the list of removals.
func (r *blobService) retryObjectRemovals(ctx context.Context) (done int, err error) {
	if r.storage == nil {
		return 0, nil
	}
	due, err := r.queries.ListObjectRemovals(ctx, db.ListObjectRemovalsParams{Since: time.Now().Add(-removalGrace).Unix(), Limit: removalBatch})
	if err != nil {
		return 0, fmt.Errorf("list object removals: %w", err)
	}
	var failed error
	inARow := 0
	for _, d := range due {
		if err := removeObject(ctx, r.db, r.queries, r.storage, d.Hash, d.Overdue); err != nil {
			failed = errors.Join(failed, err)
			if inARow++; inARow == maxRefusals {
				return done, fmt.Errorf("object storage refuses, stopped early: %w", failed)
			}
			continue
		}
		inARow = 0
		done++
	}
	return done, failed
}

// leftBehind puts parts written after their file was deleted on the list.
func (r *blobService) leftBehind(ctx context.Context, hash string) error {
	if _, err := r.queries.GetStoredBlobMeta(ctx, hash); !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	return noteRemoval(ctx, r.queries, hash, nil, false)
}

// RefreshObjectRemovalMetrics sets the figures the alert on unfinished deletes
// is built on.
func RefreshObjectRemovalMetrics(ctx context.Context, queries *db.Queries) error {
	stats, err := queries.ObjectRemovalStats(ctx)
	if err != nil {
		return err
	}
	age := 0.0
	if stats.Oldest > 0 {
		age = time.Since(time.Unix(stats.Oldest, 0)).Seconds()
	}
	metrics.ObjectRemovalsPending.Set(float64(stats.Pending))
	metrics.ObjectRemovalsOldest.Set(age)
	return nil
}
