-- name: NoteObjectRemoval :exec
-- since stays that of the first try; token is always the newest.
INSERT INTO object_removals (hash, since, token)
VALUES ($1, $2, $3)
ON CONFLICT (hash) DO UPDATE SET token = excluded.token;

-- name: NoteRemovedRecord :exec
-- What the record held, in the transaction that deletes it.
UPDATE object_removals
SET uploader_pubkey = $2, uploaded_at = $3, blob_size = $4, blob_type = $5,
    encryption_mode = $6, encrypted_dek = $7, encryption_nonce = $8, original_size = $9, owners = $10
WHERE hash = $1;

-- name: GetRemovedRecord :one
SELECT *
FROM object_removals
WHERE hash = $1 AND uploader_pubkey IS NOT NULL;

-- name: CancelObjectRemoval :exec
-- The record is back: nothing is to be removed any more.
DELETE FROM object_removals
WHERE hash = $1;

-- name: GetObjectRemovalToken :one
SELECT token
FROM object_removals
WHERE hash = $1;

-- name: FinishObjectRemoval :exec
-- Only the removal that was carried out: the file may have been stored and
-- deleted again since, and that delete is still to do.
DELETE FROM object_removals
WHERE hash = $1 AND token = $2;

-- name: FailObjectRemoval :exec
UPDATE object_removals
SET attempts = attempts + 1, last_error = $2
WHERE hash = $1;

-- name: ListObjectRemovals :many
-- What is due, oldest first. Evidence is left alone.
SELECT o.hash
FROM object_removals o
WHERE o.since <= $1
  AND NOT EXISTS (SELECT 1 FROM removed_blobs rb WHERE rb.hash = o.hash AND rb.reason = 'csam')
  AND NOT EXISTS (SELECT 1 FROM reports r WHERE lower(r.blob_hash) = o.hash AND r.reason = 'csam' AND r.status <> 'dismissed')
ORDER BY o.attempts, o.since
LIMIT $2;

-- name: ObjectRemovalStats :one
-- oldest is 0 when nothing is due.
SELECT COUNT(*) AS pending, CAST(COALESCE(MIN(o.since), 0) AS BIGINT) AS oldest
FROM object_removals o
WHERE NOT EXISTS (SELECT 1 FROM removed_blobs rb WHERE rb.hash = o.hash AND rb.reason = 'csam')
  AND NOT EXISTS (SELECT 1 FROM reports r WHERE lower(r.blob_hash) = o.hash AND r.reason = 'csam' AND r.status <> 'dismissed');

-- name: ListObjectRemovalHashes :many
SELECT hash
FROM object_removals;

-- name: ListBlobHashes :many
SELECT hash
FROM blobs;
