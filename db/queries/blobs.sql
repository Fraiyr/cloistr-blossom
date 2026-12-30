-- name: GetBlobsFromPubkey :many
-- Get all blobs owned by a user via the blob_references table. Metadata
-- only: listing must not read every file's content.
SELECT b.pubkey, b.hash, b.type, b.size, b.created, b.encryption_mode, b.encrypted_dek,
       b.encryption_nonce, b.original_size, b.ref_count, b.expires_at
FROM blobs b
INNER JOIN blob_references br ON b.hash = br.hash
WHERE br.pubkey = $1;

-- name: GetBlobsFromPubkeyLegacy :many
-- Legacy query using pubkey column directly (for backward compatibility)
SELECT *
FROM blobs
WHERE pubkey = $1;

-- name: GetBlobFromHash :one
-- A file without an owner is absent to every reader: nobody could list it or
-- take it down. Checked in the same statement, so no caller can skip it.
SELECT *
FROM blobs
WHERE blobs.hash = $1
  AND EXISTS (SELECT 1 FROM blob_references br WHERE br.hash = blobs.hash)
LIMIT 1;

-- name: GetBlobMetaFromHash :one
-- Everything but the content. Lookups that need only the record (exists,
-- descriptor) must not read the bytes. Hides ownerless files, as above.
SELECT b.pubkey, b.hash, b.type, b.size, b.created, b.encryption_mode, b.encrypted_dek,
       b.encryption_nonce, b.original_size, b.ref_count, b.expires_at
FROM blobs b
WHERE b.hash = $1
  AND EXISTS (SELECT 1 FROM blob_references br WHERE br.hash = b.hash)
LIMIT 1;

-- name: GetStoredBlobMeta :one
-- The record whether or not it is served. Only for code that acts on what is
-- stored (the dedup check on save, moderation, admin removal); never for
-- anything that answers a client.
SELECT b.pubkey, b.hash, b.type, b.size, b.created, b.encryption_mode, b.encrypted_dek,
       b.encryption_nonce, b.original_size, b.ref_count, b.expires_at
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

-- name: DeleteBlobFromHash :exec
DELETE
FROM blobs
WHERE hash = $1;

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
