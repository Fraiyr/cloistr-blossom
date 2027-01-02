-- name: GetBlobsFromPubkey :many
-- Get all blobs owned by a user via the blob_references table. Metadata
-- only: listing must not read every file's content. Files on the removed list
-- are hidden: a preserved file keeps its row and references but is shown to
-- nobody, its owner included.
SELECT b.pubkey, b.hash, b.type, b.size, b.created, b.encryption_mode, b.encrypted_dek,
       b.encryption_nonce, b.original_size, b.ref_count, b.expires_at, b.shown_created, b.shown_type
FROM blobs b
INNER JOIN blob_references br ON b.hash = br.hash
WHERE br.pubkey = $1 AND br.deleted_at IS NULL
  AND NOT EXISTS (SELECT 1 FROM removed_blobs rb WHERE rb.hash = b.hash);

-- name: GetBlobsFromPubkeyLegacy :many
-- Legacy query using pubkey column directly (for backward compatibility)
SELECT *
FROM blobs
WHERE pubkey = $1;

-- name: GetBlobFromHash :one
-- A file without an owner is absent to every reader: nobody could list it or
-- take it down. So is a hash on the removed list, even while its row is kept as
-- evidence. Checked in the same statement, so no caller can skip it.
SELECT *
FROM blobs
WHERE blobs.hash = $1
  AND EXISTS (SELECT 1 FROM blob_references br WHERE br.hash = blobs.hash AND br.deleted_at IS NULL)
  AND NOT EXISTS (SELECT 1 FROM removed_blobs rb WHERE rb.hash = blobs.hash)
LIMIT 1;

-- name: GetBlobMetaFromHash :one
-- Everything but the content. Lookups that need only the record (exists,
-- descriptor) must not read the bytes. Hides ownerless and removed
-- files, as above.
SELECT b.pubkey, b.hash, b.type, b.size, b.created, b.encryption_mode, b.encrypted_dek,
       b.encryption_nonce, b.original_size, b.ref_count, b.expires_at, b.shown_created, b.shown_type
FROM blobs b
WHERE b.hash = $1
  AND EXISTS (SELECT 1 FROM blob_references br WHERE br.hash = b.hash AND br.deleted_at IS NULL)
  AND NOT EXISTS (SELECT 1 FROM removed_blobs rb WHERE rb.hash = b.hash)
LIMIT 1;

-- name: GetStoredBlobMeta :one
-- The record whether or not it is served. Only for code that acts on what is
-- stored (the dedup check on save, moderation, admin removal); never for
-- anything that answers a client.
SELECT b.pubkey, b.hash, b.type, b.size, b.created, b.encryption_mode, b.encrypted_dek,
       b.encryption_nonce, b.original_size, b.ref_count, b.expires_at, b.shown_created, b.shown_type
FROM blobs b
WHERE b.hash = $1
LIMIT 1;

-- name: InsertBlob :execrows
-- 0 rows means the hash is already stored. Inside a transaction the insert
-- also holds the hash: a second save of the same bytes waits for the first.
INSERT INTO blobs(
  pubkey,
  hash,
  type,
  size,
  blob,
  created,
  encryption_mode,
  encrypted_dek,
  encryption_nonce,
  original_size,
  ref_count
) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)
ON CONFLICT (hash) DO NOTHING;

-- name: DeleteBlobFromHash :execrows
-- Never removes a preserved file (evidence) or one with an open csam report.
-- 0 rows means the caller must not touch the stored object either.
DELETE
FROM blobs
WHERE blobs.hash = $1
  AND NOT EXISTS (
    SELECT 1 FROM removed_blobs rb WHERE rb.hash = blobs.hash AND rb.reason = 'csam'
  )
  AND NOT EXISTS (SELECT 1 FROM reports r WHERE lower(r.blob_hash) = blobs.hash AND r.reason = 'csam' AND r.status = 'pending');

-- name: IncrementBlobRefCount :exec
UPDATE blobs
SET ref_count = ref_count + 1
WHERE hash = $1;

-- name: DecrementBlobRefCount :one
UPDATE blobs
SET ref_count = ref_count - 1
WHERE hash = $1
RETURNING ref_count;

-- name: GetBlobRefCount :one
SELECT ref_count
FROM blobs
WHERE hash = $1;

-- name: LockBlobRow :execrows
-- Takes the blob row's write lock (a no-op update; works on Postgres and
-- SQLite) so a reference add and a last-reference removal on the same hash
-- serialize. Returns 0 when the blob row no longer exists.
UPDATE blobs
SET ref_count = ref_count
WHERE hash = $1;

-- name: DropHeldHash :exec
-- Takes back a row inserted only to hold the hash (no type, no size, no owner),
-- in the same transaction.
DELETE FROM blobs
WHERE hash = $1 AND pubkey = '' AND type = '' AND size = 0;

-- name: StartBlobAnew :exec
-- An upload of a file every owner had deleted: to everyone it is a new file,
-- with its own date and type and without the old expiry. Changes nothing
-- while somebody still owns it.
UPDATE blobs
SET shown_created = $2, shown_type = $3, expires_at = NULL
WHERE blobs.hash = $1
  AND NOT EXISTS (SELECT 1 FROM blob_references br WHERE br.hash = blobs.hash AND br.deleted_at IS NULL);

-- name: RecordMediaDerivation :exec
INSERT INTO media_derivations (original_hash, processed_hash, created_at)
VALUES ($1, $2, $3)
ON CONFLICT (original_hash, processed_hash) DO NOTHING;

-- name: ListMediaDerivations :many
-- Every pair a hash is part of, as original or as processed copy.
SELECT original_hash, processed_hash
FROM media_derivations
WHERE original_hash = $1 OR processed_hash = $1;

-- name: GetStoredBlob :one
-- The whole row, bytes included, whether or not it is served. Only for putting
-- a missing object back.
SELECT *
FROM blobs
WHERE hash = $1
LIMIT 1;
