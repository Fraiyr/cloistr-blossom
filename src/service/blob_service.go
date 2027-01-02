package service

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/internal/membudget"
	"io"
	"sort"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"git.aegis-hq.xyz/coldforge/cloistr-blossom/db"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/internal/encryption"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/internal/metrics"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/internal/storage"
	"git.aegis-hq.xyz/coldforge/cloistr-blossom/src/core"
)

type blobService struct {
	db         *sql.DB
	queries    *db.Queries
	storage    storage.StorageBackend
	encryptor  *encryption.Encryptor
	cdnBaseUrl string
	log        *zap.Logger
	// screen, when set, scans bytes before they are stored (see
	// setUploadScreen). The removed-hash check does not depend on it.
	screen core.UploadScreen
	// undecidedLimit ends the wait for an undecided csam report. Zero, the
	// default, means never (see setUndecidedReportLimit).
	undecidedLimit time.Duration
	// saveSlots limits concurrent saves (see maxConcurrentSaves).
	saveSlots chan struct{}
	// heldTries counts failed tries per held deletion in this process, so
	// that a few that always fail go last instead of ending every pass.
	heldMu    sync.Mutex
	heldTries map[[2]string]int
}

// setUploadScreen installs the content scan. It is set after construction
// because the scan is built from services that themselves need this one.
func (r *blobService) setUploadScreen(screen core.UploadScreen) {
	r.screen = screen
}

// setUndecidedReportLimit lets a held deletion be carried out although nobody
// has decided on the csam report behind it. That destroys what may be evidence
// of a crime we were told about, so it is off unless the operator turns it on.
func (r *blobService) setUndecidedReportLimit(limit time.Duration) {
	r.undecidedLimit = limit
}

// checkMayStore refuses bytes that must never be stored: a hash on the
// removed list, or content the upload scan blocks. It runs inside
// SaveWithDedup so that no upload route can skip it. A removed list that
// cannot be read refuses the save: unknown is not "allowed".
func (r *blobService) checkMayStore(ctx context.Context, pubkey, sha256 string, data []byte) error {
	removed, err := r.queries.IsHashRemoved(ctx, sha256)
	if err != nil {
		return fmt.Errorf("check removed hash: %w: %w", core.ErrBlobUnavailable, err)
	}
	if removed {
		return core.ErrHashRemoved
	}
	if r.screen != nil {
		if err := r.screen.Screen(ctx, pubkey, sha256, data); err != nil {
			return err
		}
	}
	return nil
}

func NewBlobService(
	db *sql.DB,
	queries *db.Queries,
	storageBackend storage.StorageBackend,
	encryptor *encryption.Encryptor,
	cdnBaseUrl string,
	log *zap.Logger,
) (core.BlobStorage, error) {
	return &blobService{
		db:         db,
		queries:    queries,
		storage:    storageBackend,
		encryptor:  encryptor,
		cdnBaseUrl: cdnBaseUrl,
		log:        log,
		saveSlots:  make(chan struct{}, maxConcurrentSaves),
	}, nil
}

func (r *blobService) Save(
	ctx context.Context,
	pubkey string,
	sha256 string,
	url string,
	size int64,
	mimeType string,
	blob []byte,
	created int64,
	encryptionMode core.EncryptionMode,
) (*core.Blob, error) {
	var dataToStore []byte
	var encryptedDEK sql.NullString
	var encryptionNonce sql.NullString
	var originalSize sql.NullInt64
	finalEncryptionMode := string(encryptionMode)

	// Handle encryption based on mode
	switch encryptionMode {
	case core.EncryptionModeServer:
		// Server-side encryption requested
		if r.encryptor != nil && r.encryptor.IsEnabled() {
			encrypted, err := r.encryptor.Encrypt(blob)
			if err != nil {
				r.log.Error("failed to encrypt blob", zap.Error(err))
				return nil, err
			}
			dataToStore = encrypted.Ciphertext
			encryptedDEK = sql.NullString{String: encrypted.EncryptedDEK, Valid: true}
			encryptionNonce = sql.NullString{String: encrypted.Nonce, Valid: true}
			originalSize = sql.NullInt64{Int64: encrypted.OriginalSize, Valid: true}
			finalEncryptionMode = "server"
		} else {
			// Encryption requested but not available, store plaintext
			r.log.Warn("encryption requested but not enabled, storing plaintext")
			dataToStore = blob
			finalEncryptionMode = "none"
		}

	case core.EncryptionModeE2E:
		// Client already encrypted, store as-is
		dataToStore = blob
		originalSize = sql.NullInt64{Int64: size, Valid: true}
		finalEncryptionMode = "e2e"

	case core.EncryptionModeNone:
		// Plaintext storage - but check if server-side encryption is the default
		if r.encryptor != nil && r.encryptor.IsEnabled() {
			// Encrypt by default when encryption is enabled
			encrypted, err := r.encryptor.Encrypt(blob)
			if err != nil {
				r.log.Error("failed to encrypt blob", zap.Error(err))
				return nil, err
			}
			dataToStore = encrypted.Ciphertext
			encryptedDEK = sql.NullString{String: encrypted.EncryptedDEK, Valid: true}
			encryptionNonce = sql.NullString{String: encrypted.Nonce, Valid: true}
			originalSize = sql.NullInt64{Int64: encrypted.OriginalSize, Valid: true}
			finalEncryptionMode = "server"
		} else {
			dataToStore = blob
			finalEncryptionMode = "none"
		}

	default:
		dataToStore = blob
		finalEncryptionMode = "none"
	}

	if err := r.storeOwned(ctx, db.InsertBlobParams{
		Pubkey:          pubkey,
		Hash:            sha256,
		Type:            mimeType,
		Size:            int64(len(dataToStore)),
		Blob:            dataToStore,
		Created:         created,
		EncryptionMode:  finalEncryptionMode,
		EncryptedDek:    encryptedDEK,
		EncryptionNonce: encryptionNonce,
		OriginalSize:    originalSize,
		RefCount:        1, // Initial reference count
	}); err != nil {
		return nil, err
	}

	// Return original size for encrypted blobs
	returnSize := size
	if originalSize.Valid {
		returnSize = originalSize.Int64
	}

	return &core.Blob{
		Url:            url,
		Sha256:         sha256,
		Size:           returnSize,
		Type:           mimeType,
		Uploaded:       created,
		EncryptionMode: core.EncryptionMode(finalEncryptionMode),
		NIP94: &core.NIP94FileMetadata{
			Url:            url,
			MimeType:       mimeType,
			OriginalSha256: sha256,
			Sha256:         sha256,
		},
	}, nil
}

// errAlreadyStored means another save of the same bytes got there first.
var errAlreadyStored = errors.New("blob is already stored")

// storeTimeout bounds one save. The content is already in memory by then, so
// this is only the time the database and the object store take.
const storeTimeout = 30 * time.Second

// maxConcurrentSaves is how many saves may write at once in this process.
// Each holds a database connection while the object is written, and all
// replicas together have about 10: without a limit, a burst of uploads against
// a slow object store would leave none for reads.
const maxConcurrentSaves = 2

// saveSlotWait is how long a save waits for its turn. Then the client is told
// to try again shortly (503 with Retry-After) instead of hanging.
const saveSlotWait = 5 * time.Second

// saveSlot waits for a turn to write (see maxConcurrentSaves).
func (r *blobService) saveSlot(ctx context.Context) (release func(), err error) {
	wait := time.NewTimer(saveSlotWait)
	defer wait.Stop()
	select {
	case r.saveSlots <- struct{}{}:
		return func() { <-r.saveSlots }, nil
	case <-wait.C:
		metrics.SavesBusy.Inc()
		return nil, fmt.Errorf("too many saves at once: %w", core.ErrBlobUnavailable)
	case <-ctx.Done():
		return nil, fmt.Errorf("waiting to save: %w: %w", core.ErrBlobUnavailable, ctx.Err())
	}
}

// restoreObject puts a stored file's object back when object storage does not
// have it, from the same content just uploaded again. Without this the uploader
// is told "saved" and still cannot read the file. The object comes back byte
// for byte, so the record stays as it is.
func (r *blobService) restoreObject(ctx context.Context, sha256 string, content []byte) error {
	if r.storage == nil {
		return nil
	}
	exists, err := r.storage.Exists(ctx, sha256)
	if err != nil {
		return fmt.Errorf("blob %s: object store: %w: %w", sha256, core.ErrBlobUnavailable, err)
	}
	if exists {
		return nil
	}

	release, err := r.saveSlot(ctx)
	if err != nil {
		return err
	}
	defer release()
	ctx, cancel := context.WithTimeout(ctx, storeTimeout)
	defer cancel()
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	defer tx.Rollback() // never committed: the row is only held, not changed
	q := r.queries.WithTx(tx)
	held, err := q.LockBlobRow(ctx, sha256)
	if err != nil {
		return fmt.Errorf("lock blob: %w", err)
	}
	if held == 0 {
		return nil // removed meanwhile; the caller stores it anew
	}
	row, err := q.GetStoredBlob(ctx, sha256)
	if err != nil {
		return lookupError(sha256, err)
	}

	object := row.Blob
	if len(object) == 0 && row.Size > 0 {
		// The content must be the very same: it goes under the same key.
		if sha256Hex(content) != sha256 {
			return fmt.Errorf("blob %s: uploaded content does not match: %w", sha256, core.ErrBlobUnavailable)
		}
		object = content
		if row.EncryptionMode == "server" {
			if !r.IsEncryptionEnabled() {
				return fmt.Errorf("blob %s: %w: %w", sha256, core.ErrBlobUnavailable, encryption.ErrKeyUnavailable)
			}
			if object, err = r.encryptor.EncryptAgain(content, row.EncryptedDek.String, row.EncryptionNonce.String); err != nil {
				return fmt.Errorf("blob %s: %w: %w", sha256, core.ErrBlobUnavailable, err)
			}
		}
	}
	if int64(len(object)) != row.Size {
		return fmt.Errorf("blob %s: restored object would have the wrong size: %w", sha256, core.ErrBlobUnavailable)
	}
	if err := r.storage.Put(ctx, sha256, bytes.NewReader(object), int64(len(object))); err != nil {
		return fmt.Errorf("blob %s: restore object: %w: %w", sha256, core.ErrBlobUnavailable, err)
	}
	metrics.ObjectsRestored.Inc()
	r.log.Warn("missing object restored from a new upload", zap.String("hash", sha256))
	return nil
}

// storeOwned writes a new file's record, its owner and its bytes as one step.
// The record and the owner become visible together, at commit, and only after
// the bytes are in the object store. A failure at any point, the process dying
// included, therefore never leaves a file that is served but belongs to
// nobody. The worst that remains is an object nothing points at, which no
// route can reach and which storing the same bytes again replaces.
func (r *blobService) storeOwned(ctx context.Context, blob db.InsertBlobParams) error {
	// The transaction stays open while the bytes are written, so an object
	// store that hangs must not hold a database connection for good.
	release, err := r.saveSlot(ctx)
	if err != nil {
		return err
	}
	defer release()
	ctx, cancel := context.WithTimeout(ctx, storeTimeout)
	defer cancel()
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin: %w", err)
	}
	defer tx.Rollback()
	q := r.queries.WithTx(tx)

	// The insert comes first because it holds the hash until commit: of two
	// saves of the same bytes only one writes the object, so the object always
	// belongs to the record (each save encrypts with its own key).
	rows, err := q.InsertBlob(ctx, blob)
	if err != nil {
		return fmt.Errorf("insert blob: %w", err)
	}
	if rows == 0 {
		return errAlreadyStored
	}
	// The row is new, so any reference is left over from an earlier life of
	// the hash (SQLite does not cascade); it is this uploader's now as well.
	if _, err := q.CreateBlobReference(ctx, db.CreateBlobReferenceParams{
		Pubkey:  blob.Pubkey,
		Hash:    blob.Hash,
		Created: blob.Created,
	}); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("create reference: %w", err)
	}
	if r.storage != nil {
		if err := r.storage.Put(ctx, blob.Hash, bytes.NewReader(blob.Blob), int64(len(blob.Blob))); err != nil {
			_ = tx.Rollback()
			r.discardObject(ctx, blob.Hash)
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		r.discardObject(ctx, blob.Hash)
		return fmt.Errorf("commit: %w", err)
	}
	return nil
}

// discardObject removes the bytes of a save that failed after they may have
// been written.
func (r *blobService) discardObject(ctx context.Context, hash string) {
	if err := removeObject(ctx, r.db, r.queries, r.storage, hash, false); err != nil {
		r.log.Warn("bytes of a failed save remain in object storage for now, not served",
			zap.String("hash", hash),
			zap.Error(err))
	}
}

// blobFromMeta is a blob row without its content, for code that takes the
// full row type.
func blobFromMeta(m db.GetBlobMetaFromHashRow) db.Blob {
	return db.Blob{
		Pubkey:          m.Pubkey,
		Hash:            m.Hash,
		Type:            m.Type,
		Size:            m.Size,
		Created:         m.Created,
		EncryptionMode:  m.EncryptionMode,
		EncryptedDek:    m.EncryptedDek,
		EncryptionNonce: m.EncryptionNonce,
		OriginalSize:    m.OriginalSize,
		RefCount:        m.RefCount,
		ExpiresAt:       m.ExpiresAt,
		ShownCreated:    m.ShownCreated,
		ShownType:       m.ShownType,
	}
}

// lookupError sorts a failed metadata read: no row means the blob is not
// stored; anything else means the database could not answer, which callers
// must not report as not found.
func lookupError(sha256 string, err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("blob %s: %w: %w", sha256, core.ErrBlobNotFound, err)
	}
	return fmt.Errorf("blob %s: %w: %w", sha256, core.ErrBlobUnavailable, err)
}

// Exists reports whether a blob row exists. A missing row is (false, nil);
// an error means the answer is unknown.
func (r *blobService) Exists(ctx context.Context, sha256 string) (bool, error) {
	_, err := r.queries.GetBlobMetaFromHash(ctx, sha256)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return false, lookupError(sha256, err)
}

func (r *blobService) GetDescriptor(ctx context.Context, sha256 string) (*core.Blob, error) {
	meta, err := r.queries.GetBlobMetaFromHash(ctx, sha256)
	if err != nil {
		return nil, lookupError(sha256, err)
	}
	return r.descriptorFromMeta(meta), nil
}

// GetStoredDescriptor finds the record even when the file is not served. For
// moderation and admin removal only.
func (r *blobService) GetStoredDescriptor(ctx context.Context, sha256 string) (*core.Blob, error) {
	meta, err := r.queries.GetStoredBlobMeta(ctx, sha256)
	if err != nil {
		return nil, lookupError(sha256, err)
	}
	return r.descriptorFromMeta(db.GetBlobMetaFromHashRow(meta)), nil
}

func (r *blobService) descriptorFromMeta(meta db.GetBlobMetaFromHashRow) *core.Blob {
	dbBlob := blobFromMeta(meta)
	blob := r.dbBlobIntoBlobDescriptor(dbBlob)
	blob.Blob = nil
	// Report the length GetFromHash serves: plaintext for server-side
	// encryption, the stored bytes otherwise (e2e blobs are served as stored).
	if dbBlob.EncryptionMode != "server" {
		blob.Size = dbBlob.Size
	}
	return blob
}

// Peek reads at most n bytes from the start of a served file. A plain file
// in the object store is read only that far; a file this server encrypted, or
// one held only in the database, is read whole under the memory budget.
func (r *blobService) Peek(ctx context.Context, sha256 string, n int) ([]byte, error) {
	desc, err := r.GetDescriptor(ctx, sha256)
	if err != nil {
		return nil, err
	}
	if r.storage != nil && desc.EncryptionMode != core.EncryptionModeServer {
		reader, err := r.storage.Get(ctx, sha256)
		if err == nil {
			defer reader.Close()
			buf := make([]byte, n)
			got, err := io.ReadFull(reader, buf)
			if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
				return nil, err
			}
			return buf[:got], nil
		}
		if !errors.Is(err, storage.ErrBlobNotFound) {
			return nil, err
		}
	}
	release, ok := membudget.ReserveFile(desc.Size)
	if !ok {
		return nil, membudget.ErrBusy
	}
	defer release()
	full, err := r.GetFromHash(ctx, sha256)
	if err != nil {
		return nil, err
	}
	if len(full.Blob) > n {
		return full.Blob[:n], nil
	}
	return full.Blob, nil
}

// OpenStream opens a served file for streaming from the object store. The
// record decides, exactly as for GetFromHash, whether the file is served at
// all. A file this server encrypted must be decrypted whole; a file whose
// object is missing (held only in the database) or whose object size does
// not match the record goes the whole-file way, which knows what to do.
func (r *blobService) OpenStream(ctx context.Context, sha256 string) (*core.BlobStream, error) {
	rg, ok := r.storage.(storage.RangeGetter)
	if r.storage == nil || !ok {
		return nil, core.ErrNotStreamable
	}
	desc, err := r.GetDescriptor(ctx, sha256)
	if err != nil {
		return nil, err
	}
	if desc.EncryptionMode == core.EncryptionModeServer || desc.Size <= 0 {
		return nil, core.ErrNotStreamable
	}
	size, err := r.storage.Size(ctx, sha256)
	if err != nil || size != desc.Size {
		return nil, core.ErrNotStreamable
	}
	content := &loggedContent{ReadSeekCloser: storage.NewRangeReadSeeker(ctx, rg, sha256, size), ctx: ctx, log: r.log, hash: sha256}
	return &core.BlobStream{Blob: desc, Content: content}, nil
}

// loggedContent logs a read the object store failed; a reader who went away
// is not one.
type loggedContent struct {
	io.ReadSeekCloser
	ctx  context.Context
	log  *zap.Logger
	hash string
}

func (c *loggedContent) Read(p []byte) (int, error) {
	n, err := c.ReadSeekCloser.Read(p)
	if err != nil && !errors.Is(err, io.EOF) && c.ctx.Err() == nil {
		c.log.Error("reading a file from object storage failed during a download", zap.String("hash", c.hash), zap.Error(err))
	}
	return n, err
}

func (r *blobService) GetFromHash(ctx context.Context, sha256 string) (*core.Blob, error) {
	dbBlob, err := r.queries.GetBlobFromHash(ctx, sha256)
	if err != nil {
		return nil, lookupError(sha256, err)
	}

	blob := r.dbBlobIntoBlobDescriptor(dbBlob)

	// If we have a storage backend and the DB blob data is empty, fetch from
	// storage. A failed read is an error, never a blob with no bytes: callers
	// would serve or copy the empty content as if it were the file. A file that
	// is empty itself needs no look there.
	if r.storage != nil && len(dbBlob.Blob) == 0 && dbBlob.Size > 0 {
		reader, err := r.storage.Get(ctx, sha256)
		if errors.Is(err, storage.ErrBlobNotFound) {
			_, recordErr := r.GetDescriptor(ctx, sha256)
			return nil, objectMissing(r.log, sha256, recordErr)
		}
		if err != nil {
			return nil, fmt.Errorf("blob %s: %w: %w", sha256, core.ErrBlobUnavailable, err)
		}
		defer reader.Close()
		data, err := io.ReadAll(reader)
		if err != nil {
			return nil, fmt.Errorf("blob %s: read content: %w: %w", sha256, core.ErrBlobUnavailable, err)
		}
		if int64(len(data)) != dbBlob.Size {
			// Cut short or not this file: never sent as if it were whole.
			r.log.Error("object size does not match the record", zap.String("hash", sha256),
				zap.Int64("recorded", dbBlob.Size), zap.Int("stored", len(data)))
			return nil, fmt.Errorf("blob %s: object size does not match the record: %w", sha256, core.ErrBlobUnavailable)
		}
		blob.Blob = data
	}

	// Decrypt if server-side encrypted. Without a key the stored bytes are
	// ciphertext, so refuse rather than serve them as the blob.
	if dbBlob.EncryptionMode == "server" && !r.IsEncryptionEnabled() {
		r.log.Error("server-side encrypted blob requested but no master key is configured",
			zap.String("hash", sha256))
		return nil, fmt.Errorf("blob %s: %w", sha256, encryption.ErrKeyUnavailable)
	}
	if dbBlob.EncryptionMode == "server" {
		encryptedBlob := &encryption.EncryptedBlob{
			Ciphertext:     blob.Blob,
			EncryptedDEK:   dbBlob.EncryptedDek.String,
			Nonce:          dbBlob.EncryptionNonce.String,
			EncryptionMode: encryption.ModeServer,
		}

		decrypted, err := r.encryptor.Decrypt(encryptedBlob)
		if err != nil {
			r.log.Error("failed to decrypt blob", zap.String("hash", sha256), zap.Error(err))
			return nil, fmt.Errorf("blob %s: %w", sha256, err)
		}
		blob.Blob = decrypted

		// Use original size
		if dbBlob.OriginalSize.Valid {
			blob.Size = dbBlob.OriginalSize.Int64
		}
	}

	return blob, nil
}

func (r *blobService) GetFromPubkey(ctx context.Context, pubkey string) ([]*core.Blob, error) {
	rows, err := r.queries.GetBlobsFromPubkey(ctx, pubkey)
	if err != nil {
		return nil, err
	}

	blobs := make([]*core.Blob, len(rows))
	for i, row := range rows {
		blobs[i] = r.dbBlobIntoBlobDescriptor(blobFromMeta(db.GetBlobMetaFromHashRow(row)))
	}

	return blobs, nil
}

// The date and type people see (see StartBlobAnew).
const (
	shownCreated = "COALESCE(b.shown_created, b.created)"
	shownType    = "COALESCE(b.shown_type, b.type)"
)

func (r *blobService) GetFromPubkeyWithFilter(ctx context.Context, pubkey string, filter *core.BlobFilter) (*core.BlobListResult, error) {
	// Build dynamic query with filters using blob_references for dedup support
	// Uses COUNT(*) OVER() window function to get total count in a single query (50% fewer DB round trips)
	baseQuery := `SELECT b.pubkey, b.hash, ` + shownType + `, b.size, ` + shownCreated + `, b.encryption_mode, b.encrypted_dek, b.encryption_nonce, b.original_size,
		COUNT(*) OVER() as total_count
		FROM blobs b
		INNER JOIN blob_references br ON b.hash = br.hash
		WHERE br.pubkey = $1 AND br.deleted_at IS NULL
		AND NOT EXISTS (SELECT 1 FROM removed_blobs rb WHERE rb.hash = b.hash)`
	args := []interface{}{pubkey}
	argIndex := 2

	// Apply type prefix filter
	if filter != nil && filter.TypePrefix != "" {
		baseQuery += fmt.Sprintf(" AND "+shownType+" LIKE $%d", argIndex)
		args = append(args, filter.TypePrefix+"%")
		argIndex++
	}

	// Apply since filter
	if filter != nil && filter.Since > 0 {
		baseQuery += fmt.Sprintf(" AND "+shownCreated+" >= $%d", argIndex)
		args = append(args, filter.Since)
		argIndex++
	}

	// Apply until filter
	if filter != nil && filter.Until > 0 {
		baseQuery += fmt.Sprintf(" AND "+shownCreated+" <= $%d", argIndex)
		args = append(args, filter.Until)
		argIndex++
	}

	// Apply sorting
	if filter != nil && filter.SortDesc {
		baseQuery += " ORDER BY " + shownCreated + " DESC"
	} else {
		baseQuery += " ORDER BY " + shownCreated + " ASC"
	}

	// Apply pagination
	if filter != nil && filter.Limit > 0 {
		baseQuery += fmt.Sprintf(" LIMIT $%d", argIndex)
		args = append(args, filter.Limit)
		argIndex++

		if filter.Offset > 0 {
			baseQuery += fmt.Sprintf(" OFFSET $%d", argIndex)
			args = append(args, filter.Offset)
		}
	}

	// Execute single query that returns both data and count
	rows, err := r.db.QueryContext(ctx, baseQuery, args...)
	if err != nil {
		return nil, fmt.Errorf("query blobs: %w", err)
	}
	defer rows.Close()

	var blobs []*core.Blob
	var total int64
	for rows.Next() {
		var dbBlob db.Blob
		var rowTotal int64
		if err := rows.Scan(
			&dbBlob.Pubkey,
			&dbBlob.Hash,
			&dbBlob.Type,
			&dbBlob.Size,
			&dbBlob.Created,
			&dbBlob.EncryptionMode,
			&dbBlob.EncryptedDek,
			&dbBlob.EncryptionNonce,
			&dbBlob.OriginalSize,
			&rowTotal,
		); err != nil {
			return nil, fmt.Errorf("scan blob: %w", err)
		}
		// Total count is the same for all rows, just take it from first row
		if total == 0 {
			total = rowTotal
		}
		blobs = append(blobs, r.dbBlobIntoBlobDescriptor(dbBlob))
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate blobs: %w", err)
	}

	return &core.BlobListResult{
		Blobs: blobs,
		Total: total,
	}, nil
}

// SearchBlobs searches across all blobs on the server with optional filtering
// (MIME type prefix, created time range, size range, uploader) and pagination.
// It mirrors GetFromPubkeyWithFilter but is not scoped to a single pubkey, so it
// is intended for administrative/moderation use rather than public enumeration.
func (r *blobService) SearchBlobs(ctx context.Context, filter *core.BlobFilter) (*core.BlobListResult, error) {
	// When a pubkey is supplied, join blob_references so dedup'd uploads are
	// attributed to the requesting uploader; otherwise scan the canonical
	// blobs table directly.
	baseQuery := `SELECT b.pubkey, b.hash, ` + shownType + `, b.size, ` + shownCreated + `, b.encryption_mode, b.encrypted_dek, b.encryption_nonce, b.original_size,
		COUNT(*) OVER() as total_count
		FROM blobs b`
	args := []interface{}{}
	argIndex := 1
	conditions := []string{}

	if filter != nil && filter.Pubkey != "" {
		baseQuery += " INNER JOIN blob_references br ON b.hash = br.hash"
		conditions = append(conditions, fmt.Sprintf("br.pubkey = $%d", argIndex))
		args = append(args, filter.Pubkey)
		argIndex++
	}

	if filter != nil && filter.TypePrefix != "" {
		conditions = append(conditions, fmt.Sprintf(shownType+" LIKE $%d", argIndex))
		args = append(args, filter.TypePrefix+"%")
		argIndex++
	}
	if filter != nil && filter.Since > 0 {
		conditions = append(conditions, fmt.Sprintf(shownCreated+" >= $%d", argIndex))
		args = append(args, filter.Since)
		argIndex++
	}
	if filter != nil && filter.Until > 0 {
		conditions = append(conditions, fmt.Sprintf(shownCreated+" <= $%d", argIndex))
		args = append(args, filter.Until)
		argIndex++
	}
	if filter != nil && filter.MinSize > 0 {
		conditions = append(conditions, fmt.Sprintf("b.size >= $%d", argIndex))
		args = append(args, filter.MinSize)
		argIndex++
	}
	if filter != nil && filter.MaxSize > 0 {
		conditions = append(conditions, fmt.Sprintf("b.size <= $%d", argIndex))
		args = append(args, filter.MaxSize)
		argIndex++
	}

	if len(conditions) > 0 {
		baseQuery += " WHERE " + strings.Join(conditions, " AND ")
	}

	if filter != nil && filter.SortDesc {
		baseQuery += " ORDER BY " + shownCreated + " DESC"
	} else {
		baseQuery += " ORDER BY " + shownCreated + " ASC"
	}

	if filter != nil && filter.Limit > 0 {
		baseQuery += fmt.Sprintf(" LIMIT $%d", argIndex)
		args = append(args, filter.Limit)
		argIndex++

		if filter.Offset > 0 {
			baseQuery += fmt.Sprintf(" OFFSET $%d", argIndex)
			args = append(args, filter.Offset)
		}
	}

	rows, err := r.db.QueryContext(ctx, baseQuery, args...)
	if err != nil {
		return nil, fmt.Errorf("search blobs: %w", err)
	}
	defer rows.Close()

	// Initialize to an empty (non-nil) slice so an empty result serializes as
	// "blobs":[] rather than "blobs":null.
	blobs := make([]*core.Blob, 0)
	var total int64
	for rows.Next() {
		var dbBlob db.Blob
		var rowTotal int64
		if err := rows.Scan(
			&dbBlob.Pubkey,
			&dbBlob.Hash,
			&dbBlob.Type,
			&dbBlob.Size,
			&dbBlob.Created,
			&dbBlob.EncryptionMode,
			&dbBlob.EncryptedDek,
			&dbBlob.EncryptionNonce,
			&dbBlob.OriginalSize,
			&rowTotal,
		); err != nil {
			return nil, fmt.Errorf("scan blob: %w", err)
		}
		// COUNT(*) OVER() is identical on every row.
		total = rowTotal
		blobs = append(blobs, r.dbBlobIntoBlobDescriptor(dbBlob))
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate blobs: %w", err)
	}

	return &core.BlobListResult{
		Blobs: blobs,
		Total: total,
	}, nil
}

func (r *blobService) DeleteFromHash(ctx context.Context, sha256 string) error {
	// Delete from database first
	deleted, err := deleteRecord(ctx, r.db, r.queries, sha256, func(q *db.Queries) (bool, error) {
		rows, err := q.DeleteBlobFromHash(ctx, sha256)
		return rows > 0, err
	})
	if err != nil {
		return err
	}
	if !deleted {
		// Either the row was already gone, or the database refused because the
		// file is evidence. Only the first may go on to remove the object.
		evidence, err := isEvidence(ctx, r.queries, sha256)
		if err != nil {
			return err
		}
		if evidence {
			return core.ErrBlobPreserved
		}
	}

	if err := removeObject(ctx, r.db, r.queries, r.storage, sha256, false); err != nil {
		r.log.Warn("failed to delete blob from storage backend",
			zap.String("hash", sha256),
			zap.Error(err))
		// Not an error for the caller: it is on the list and tried again.
	}

	return nil
}

func (r *blobService) IsEncryptionEnabled() bool {
	return r.encryptor != nil && r.encryptor.IsEnabled()
}

func (r *blobService) dbBlobIntoBlobDescriptor(blob db.Blob) *core.Blob {
	url := r.cdnBaseUrl + "/" + blob.Hash
	if blob.ShownCreated.Valid {
		blob.Created, blob.Type = blob.ShownCreated.Int64, blob.ShownType.String
	}

	// Use original size for encrypted blobs
	size := blob.Size
	if blob.OriginalSize.Valid {
		size = blob.OriginalSize.Int64
	}

	return &core.Blob{
		Pubkey:         blob.Pubkey,
		Url:            url,
		Sha256:         blob.Hash,
		Size:           size,
		Type:           blob.Type,
		Blob:           blob.Blob,
		Uploaded:       blob.Created,
		EncryptionMode: core.EncryptionMode(blob.EncryptionMode),
		NIP94: &core.NIP94FileMetadata{
			Url:            url,
			MimeType:       blob.Type,
			OriginalSha256: blob.Hash,
			Sha256:         blob.Hash,
		},
	}
}

// SaveWithDedup saves a blob with content-addressable deduplication.
// If the blob already exists, it creates a reference without re-storing data.
func (r *blobService) SaveWithDedup(
	ctx context.Context,
	pubkey string,
	sha256 string,
	url string,
	size int64,
	mimeType string,
	blob []byte,
	created int64,
	encryptionMode core.EncryptionMode,
) (*core.Blob, bool, error) {
	// Before anything else, including adding a reference to bytes already
	// stored: a removed blob must not come back to anyone by any route.
	if err := r.checkMayStore(ctx, pubkey, sha256, blob); err != nil {
		return nil, false, err
	}

	// Referencing and storing can each lose a race against the other: the last
	// owner removes the blob while we add a reference, or another save stores it
	// while we do. Either way the other branch is then the right one.
	for attempt := 0; attempt < 3; attempt++ {
		existing, added, err := r.referenceExisting(ctx, pubkey, sha256, mimeType, blob, created)
		if err != nil {
			return nil, false, err
		}
		if existing != nil {
			return existing, added, nil
		}

		saved, err := r.Save(ctx, pubkey, sha256, url, size, mimeType, blob, created, encryptionMode)
		if errors.Is(err, errAlreadyStored) {
			continue
		}
		if err != nil {
			return nil, false, err
		}
		r.log.Info("new blob saved with dedup tracking",
			zap.String("pubkey", pubkey),
			zap.String("hash", sha256))
		return saved, true, nil
	}
	return nil, false, fmt.Errorf("blob %s: stored and removed repeatedly while saving: %w", sha256, core.ErrBlobUnavailable)
}

// referenceExisting makes pubkey an owner of a blob that is already stored,
// including one an interrupted save left without any owner. It returns nil
// when the blob is not stored. added is false when pubkey already owned it.
func (r *blobService) referenceExisting(ctx context.Context, pubkey, sha256, mimeType string, content []byte, created int64) (existing *core.Blob, added bool, err error) {
	meta, err := r.queries.GetStoredBlobMeta(ctx, sha256)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		// Unknown is not absent: storing again on a failed read would race
		// the existing row instead of referencing it.
		return nil, false, lookupError(sha256, err)
	}
	existing = r.dbBlobIntoBlobDescriptor(blobFromMeta(db.GetBlobMetaFromHashRow(meta)))

	// Before anybody is told that the file is stored.
	if err := r.restoreObject(ctx, sha256, content); err != nil {
		return nil, false, err
	}

	hasRef, err := r.HasReference(ctx, pubkey, sha256)
	if err != nil {
		r.log.Error("failed to check blob reference", zap.Error(err))
		return nil, false, fmt.Errorf("check reference: %w", err)
	}
	if hasRef {
		// User already has this blob - return existing, nothing to charge
		return existing, false, nil
	}

	// Create reference for this user, under the blob row's lock so it
	// cannot interleave with the removal of the last other reference.
	added, gone, err := r.addReference(ctx, pubkey, sha256, mimeType, created)
	if err != nil {
		r.log.Error("failed to create blob reference", zap.Error(err))
		return nil, false, fmt.Errorf("create reference: %w", err)
	}
	if gone {
		return nil, false, nil
	}
	if added {
		r.log.Info("blob deduplicated - created reference",
			zap.String("pubkey", pubkey),
			zap.String("hash", sha256))
		// Its date and type may just have changed.
		meta, err := r.queries.GetStoredBlobMeta(ctx, sha256)
		if err != nil {
			return nil, false, lookupError(sha256, err)
		}
		existing = r.dbBlobIntoBlobDescriptor(blobFromMeta(db.GetBlobMetaFromHashRow(meta)))
	}
	// added is false when the reference already existed (a concurrent save by
	// this key), which is the state this call wants.
	return existing, added, nil
}

// HasReference checks if a user has a reference to a blob.
func (r *blobService) HasReference(ctx context.Context, pubkey string, sha256 string) (bool, error) {
	exists, err := r.queries.HasBlobReference(ctx, db.HasBlobReferenceParams{
		Pubkey: pubkey,
		Hash:   sha256,
	})
	if err != nil {
		return false, err
	}
	return exists, nil
}

// Steward is the one owner who may change what everybody sees of a file: its
// subtitles, pin and torrent. Anybody who uploads the same bytes becomes an
// owner, so a stranger could download a public file, upload it again and then
// change it for everyone. The steward is the first uploader while they still
// own the file, and after that the owner whose reference is oldest. Empty
// when nobody owns it.
func (r *blobService) Steward(ctx context.Context, sha256 string) (string, error) {
	refs, err := r.queries.GetBlobReferencesByHash(ctx, sha256)
	if err != nil {
		return "", err
	}
	if len(refs) == 0 {
		return "", nil
	}
	meta, err := r.queries.GetStoredBlobMeta(ctx, sha256)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	oldest := refs[0]
	for _, ref := range refs {
		if err == nil && ref.Pubkey == meta.Pubkey {
			return ref.Pubkey, nil
		}
		if ref.Created < oldest.Created || (ref.Created == oldest.Created && ref.Pubkey < oldest.Pubkey) {
			oldest = ref
		}
	}
	return oldest.Pubkey, nil
}

// ListReferenceOwners returns every pubkey holding a reference to a blob.
func (r *blobService) ListReferenceOwners(ctx context.Context, sha256 string) ([]string, error) {
	refs, err := r.queries.GetBlobReferencesByHash(ctx, sha256)
	if err != nil {
		return nil, err
	}
	owners := make([]string, 0, len(refs))
	for _, ref := range refs {
		owners = append(owners, ref.Pubkey)
	}
	return owners, nil
}

// DeleteReference removes a user's reference to a blob.
// If this was the last reference, the actual blob is deleted.
func (r *blobService) DeleteReference(ctx context.Context, pubkey string, sha256 string) (bool, error) {
	pending := false
	last, err := r.dropReference(ctx, sha256, func(q *db.Queries) (int64, error) {
		var err error
		if pending, err = q.HasPendingCSAMReport(ctx, sha256); err != nil {
			return 0, fmt.Errorf("check reports: %w", err)
		}
		if pending {
			// Evidence until a person has decided. For the owner this is an
			// ordinary delete; CarryOutHeldDeletions finishes it.
			return q.HideBlobReference(ctx, db.HideBlobReferenceParams{
				Pubkey: pubkey, Hash: sha256,
				DeletedAt: sql.NullInt64{Int64: time.Now().Unix(), Valid: true},
			})
		}
		return q.DeleteBlobReference(ctx, db.DeleteBlobReferenceParams{Pubkey: pubkey, Hash: sha256})
	}, func() bool { return !pending }, false)
	if err != nil {
		return false, err
	}
	r.log.Info("blob reference deleted",
		zap.String("pubkey", pubkey),
		zap.String("hash", sha256),
		zap.Bool("last_reference", last))
	return last, nil
}

// dropReference removes one owner through remove, and the file with it when
// that was the last owner. finish reports, after remove, whether the row is
// really gone; when it is only hidden the file stays. overdue: see removeObject.
//
// One transaction, taking the blob row's lock first (the same order as
// addReference, so the two serialize and cannot deadlock):
//   - remove's row count decides whether this call removed anything, so
//     concurrent deletes credit once;
//   - a ref_count error aborts the whole removal instead of being logged
//     and leaving a wrong count behind;
//   - the blob row goes only if no reference row remains, re-checked by
//     the database (DeleteOwnerlessBlob), never because ref_count hit 0.
func (r *blobService) dropReference(ctx context.Context, sha256 string, remove func(*db.Queries) (int64, error), finish func() bool, overdue bool) (bool, error) {
	// Refuse before changing anything when the object store cannot be
	// reached: removing the last reference would drop the record while the
	// bytes stay behind with nothing pointing at them. A missing object is
	// fine (the content is already gone), so only an error stops the delete.
	if r.storage != nil {
		if _, err := r.storage.Exists(ctx, sha256); err != nil {
			return false, fmt.Errorf("blob %s: object store: %w: %w", sha256, core.ErrBlobUnavailable, err)
		}
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("begin: %w", err)
	}
	defer tx.Rollback()
	q := r.queries.WithTx(tx)

	if _, err := q.LockBlobRow(ctx, sha256); err != nil {
		return false, fmt.Errorf("lock blob: %w", err)
	}
	record, err := recordOf(ctx, q, sha256)
	if err != nil {
		return false, err
	}
	removed, err := remove(q)
	if err != nil {
		return false, fmt.Errorf("delete reference: %w", err)
	}
	if removed == 0 {
		return false, core.ErrReferenceNotFound
	}
	last := false
	if finish() {
		if _, err := q.DecrementBlobRefCount(ctx, sha256); err != nil && !errors.Is(err, sql.ErrNoRows) {
			return false, fmt.Errorf("decrement ref count: %w", err)
		}
		if overdue {
			_, err = q.DeleteOverdueBlob(ctx, sha256)
		} else {
			_, err = q.DeleteOwnerlessBlob(ctx, sha256)
		}
		last = err == nil
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return false, fmt.Errorf("remove ownerless blob: %w", err)
		}
		if last {
			if err := noteRemoval(ctx, q, sha256, record, overdue); err != nil {
				return false, err
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("commit: %w", err)
	}

	if last {
		if err := removeObject(ctx, r.db, r.queries, r.storage, sha256, overdue); err != nil {
			// The reference and row are gone, so the caller still owes the
			// credit (nil error). The bytes are on the list and tried again.
			r.log.Error("failed to delete blob bytes after last reference removed",
				zap.String("hash", sha256),
				zap.Error(err))
		}
	}
	return last, nil
}

// RecordDerivation notes that processed was made from original.
func (r *blobService) RecordDerivation(ctx context.Context, original, processed string) error {
	if err := r.queries.RecordMediaDerivation(ctx, db.RecordMediaDerivationParams{
		OriginalHash:  original,
		ProcessedHash: processed,
		CreatedAt:     time.Now().Unix(),
	}); err != nil {
		return fmt.Errorf("record derivation: %w: %w", core.ErrBlobUnavailable, err)
	}
	return nil
}

// heldDeletionBatch bounds one pass of CarryOutHeldDeletions.
const heldDeletionBatch = 500

// CarryOutHeldDeletions finishes deletes a csam report held back, once no such
// report is open. The owner was credited when they deleted the file, so nobody
// is credited here.
func (r *blobService) CarryOutHeldDeletions(ctx context.Context) (int, error) {
	cutoff := sql.NullInt64{Int64: 0, Valid: true} // no delete is that old
	if r.undecidedLimit > 0 {
		cutoff.Int64 = time.Now().Add(-r.undecidedLimit).Unix()
	}
	held, err := r.queries.ListHeldDeletions(ctx, db.ListHeldDeletionsParams{DeletedAt: cutoff, Limit: heldDeletionBatch})
	if err != nil {
		return 0, fmt.Errorf("list held deletions: %w", err)
	}
	// The fewest failed tries first, as the list of removals does: otherwise
	// maxRefusals entries that always fail end every pass before the rest.
	r.heldMu.Lock()
	tries := make(map[[2]string]int, len(held))
	for _, h := range held {
		if n := r.heldTries[[2]string{h.Pubkey, h.Hash}]; n > 0 {
			tries[[2]string{h.Pubkey, h.Hash}] = n
		}
	}
	r.heldTries = tries // only what is still held is remembered
	r.heldMu.Unlock()
	sort.SliceStable(held, func(i, j int) bool {
		return tries[[2]string{held[i].Pubkey, held[i].Hash}] < tries[[2]string{held[j].Pubkey, held[j].Hash}]
	})
	failedTry := func(key [2]string) {
		r.heldMu.Lock()
		r.heldTries[key]++
		r.heldMu.Unlock()
	}
	done, inARow := 0, 0
	var failed error
	for _, h := range held {
		_, err := r.dropReference(ctx, h.Hash, func(q *db.Queries) (int64, error) {
			return q.DeleteHeldReference(ctx, db.DeleteHeldReferenceParams{Pubkey: h.Pubkey, Hash: h.Hash, DeletedAt: cutoff})
		}, func() bool { return true }, r.undecidedLimit > 0)
		if errors.Is(err, core.ErrReferenceNotFound) {
			continue // changed since the listing
		}
		if err != nil {
			// The next pass tries this one again; the others go on, unless the
			// store refuses everything.
			failedTry([2]string{h.Pubkey, h.Hash})
			failed = errors.Join(failed, err)
			if inARow++; inARow == maxRefusals {
				return done, fmt.Errorf("stopped early: %w", failed)
			}
			continue
		}
		inARow = 0
		done++
	}
	return done, failed
}

// runHeldDeletions carries out held and unfinished deletions once an hour. Every replica runs
// it; the row lock makes each delete happen once.
func runHeldDeletions(ctx context.Context, blobs core.BlobStorage) {
	log := zap.NewNop()
	if b, ok := blobs.(*blobService); ok {
		log = b.log
	}
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for {
		n, err := blobs.CarryOutHeldDeletions(ctx)
		if err != nil {
			log.Warn("held deletions: some failed, trying again next hour", zap.Error(err))
		}
		if n > 0 {
			log.Info("held deletions carried out", zap.Int("count", n))
		}
		if b, ok := blobs.(*blobService); ok {
			n, err := b.retryObjectRemovals(ctx)
			if err != nil {
				log.Warn("unfinished deletes: some failed again, trying next hour", zap.Error(err))
			}
			if n > 0 {
				log.Info("unfinished deletes carried out", zap.Int("count", n))
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// isEvidence reports whether nobody may delete the file: it is preserved, or a
// csam report about it has not been dismissed.
func isEvidence(ctx context.Context, queries *db.Queries, hash string) (bool, error) {
	preserved, err := queries.IsHashPreserved(ctx, hash)
	if err != nil {
		return false, fmt.Errorf("check preserved hash: %w", err)
	}
	if preserved {
		return true, nil
	}
	reported, err := queries.HasCSAMReport(ctx, hash)
	if err != nil {
		return false, fmt.Errorf("check csam reports: %w", err)
	}
	return reported, nil
}

// addReference gives pubkey a reference to an existing blob, in one
// transaction under the blob row's lock. added is false when pubkey already
// had one; gone is true when the blob row no longer exists (its last owner
// removed it), in which case nothing was written.
func (r *blobService) addReference(ctx context.Context, pubkey, sha256, mimeType string, created int64) (added, gone bool, err error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return false, false, fmt.Errorf("begin: %w", err)
	}
	defer tx.Rollback()
	q := r.queries.WithTx(tx)

	locked, err := q.LockBlobRow(ctx, sha256)
	if err != nil {
		return false, false, fmt.Errorf("lock blob: %w", err)
	}
	if locked == 0 {
		return false, true, nil
	}
	if err := q.StartBlobAnew(ctx, db.StartBlobAnewParams{
		Hash:         sha256,
		ShownCreated: sql.NullInt64{Int64: created, Valid: true},
		ShownType:    sql.NullString{String: mimeType, Valid: true},
	}); err != nil {
		return false, false, fmt.Errorf("start anew: %w", err)
	}
	if err := q.NoteTakenBackDeletion(ctx, db.NoteTakenBackDeletionParams{Pubkey: pubkey, Hash: sha256, Column3: time.Now().Unix()}); err != nil {
		return false, false, fmt.Errorf("note taken back delete: %w", err)
	}
	_, err = q.CreateBlobReference(ctx, db.CreateBlobReferenceParams{
		Pubkey:  pubkey,
		Hash:    sha256,
		Created: created,
	})
	// No rows: ON CONFLICT DO NOTHING, the reference already existed.
	if errors.Is(err, sql.ErrNoRows) {
		return false, false, tx.Commit()
	}
	if err != nil {
		return false, false, err
	}
	if err := q.IncrementBlobRefCount(ctx, sha256); err != nil {
		return false, false, fmt.Errorf("increment ref count: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return false, false, fmt.Errorf("commit: %w", err)
	}
	return true, false, nil
}
