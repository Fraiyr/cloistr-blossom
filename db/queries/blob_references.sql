-- An owner whose deleted_at is set has deleted the file. The row is still
-- there only because a csam report about the file is open: to everyone the file
-- is gone, and every query here that asks who owns it leaves the row out.

-- name: CreateBlobReference :one
-- An owner who uploads the file again takes their delete back.
INSERT INTO blob_references (pubkey, hash, created)
VALUES ($1, $2, $3)
ON CONFLICT (pubkey, hash) DO UPDATE SET deleted_at = NULL
WHERE blob_references.deleted_at IS NOT NULL
RETURNING *;

-- name: GetBlobReference :one
SELECT *
FROM blob_references
WHERE pubkey = $1 AND hash = $2 AND deleted_at IS NULL
LIMIT 1;

-- name: DeleteBlobReference :execrows
-- Who uploaded a preserved file, and when, is evidence too.
DELETE FROM blob_references
WHERE blob_references.pubkey = $1 AND blob_references.hash = $2
  AND NOT EXISTS (
    SELECT 1 FROM removed_blobs rb WHERE rb.hash = blob_references.hash AND rb.reason = 'csam'
  );

-- name: GetBlobReferencesByHash :many
SELECT *
FROM blob_references
WHERE hash = $1 AND deleted_at IS NULL;

-- name: GetBlobReferencesByPubkey :many
SELECT *
FROM blob_references
WHERE pubkey = $1 AND deleted_at IS NULL;

-- name: CountBlobReferences :one
SELECT COUNT(*) as count
FROM blob_references
WHERE hash = $1 AND deleted_at IS NULL;

-- name: HasBlobReference :one
SELECT EXISTS(
    SELECT 1 FROM blob_references
    WHERE pubkey = $1 AND hash = $2 AND deleted_at IS NULL
) as has_reference;
-- The alias is NOT "exists": that is a reserved word in SQLite, where the
-- query then fails with `near "exists": syntax error`. Because the caller
-- discarded this error, every SQLite deployment silently reported "no
-- reference" for blobs it did have, and the dedup path fell through to an
-- insert that conflicted. Postgres accepts either alias, so the bug was
-- invisible in production and only bit self-hosters.

-- name: HideBlobReference :execrows
-- An owner's delete while a csam report about the file is open: the file is
-- gone for them, the record of who uploaded it and when stays.
UPDATE blob_references
SET deleted_at = $3
WHERE blob_references.pubkey = $1 AND blob_references.hash = $2 AND deleted_at IS NULL
  AND NOT EXISTS (
    SELECT 1 FROM removed_blobs rb WHERE rb.hash = blob_references.hash AND rb.reason = 'csam'
  );

-- name: InsertHiddenReference :exec
-- An owner who had already deleted the file when a report about it came. A row
-- left over from before (SQLite does not cascade) is hidden as well: with the
-- record back it would show the file to everyone.
INSERT INTO blob_references (pubkey, hash, created, deleted_at)
VALUES ($1, $2, $3, $4)
ON CONFLICT (pubkey, hash) DO UPDATE SET deleted_at = excluded.deleted_at;

-- name: HideReportedBlobReferences :many
-- The same for every owner at once, for expiry. Changes nothing unless such a
-- report is open.
UPDATE blob_references
SET deleted_at = $2
WHERE blob_references.hash = $1 AND deleted_at IS NULL
  AND EXISTS (SELECT 1 FROM reports r WHERE lower(r.blob_hash) = blob_references.hash AND r.reason = 'csam' AND r.status = 'pending')
  AND NOT EXISTS (
    SELECT 1 FROM removed_blobs rb WHERE rb.hash = blob_references.hash AND rb.reason = 'csam'
  )
RETURNING pubkey;

-- name: ListAllBlobOwners :many
-- Everyone who uploaded the file, those who have deleted it since included.
-- For moderation only.
SELECT pubkey
FROM blob_references
WHERE hash = $1
ORDER BY created;

-- name: ListOwnersAtDelete :many
-- For the note a delete leaves until the bytes are gone.
SELECT pubkey, created
FROM blob_references
WHERE hash = $1
ORDER BY created, pubkey;

-- name: ListHeldDeletions :many
-- Deletes that waited for a report and may now be carried out: nobody has the
-- report open any more. $1 is 0 unless the operator has set a limit in days
-- for undecided reports; then deletes older than it are carried out as well,
-- once the NEWEST undecided report is older than it too: a report that came
-- long after the delete has had no time to be looked at.
SELECT br.pubkey, br.hash
FROM blob_references br
WHERE br.deleted_at IS NOT NULL
  AND ((br.deleted_at <= $1 AND NOT EXISTS (SELECT 1 FROM reports r WHERE lower(r.blob_hash) = br.hash AND r.reason = 'csam' AND r.status = 'pending' AND r.created_at > $1))
       OR NOT EXISTS (SELECT 1 FROM reports r WHERE lower(r.blob_hash) = br.hash AND r.reason = 'csam' AND r.status = 'pending'))
  AND NOT EXISTS (
    SELECT 1 FROM removed_blobs rb WHERE rb.hash = br.hash AND rb.reason = 'csam'
  )
ORDER BY br.deleted_at
LIMIT $2;

-- name: DeleteHeldReference :execrows
-- Carries one out. Every condition is checked again: the owner may have
-- uploaded the file again, or a moderator preserved it, since the listing.
DELETE FROM blob_references
WHERE blob_references.pubkey = $1 AND blob_references.hash = $2
  AND deleted_at IS NOT NULL
  AND ((blob_references.deleted_at <= $3 AND NOT EXISTS (SELECT 1 FROM reports r WHERE lower(r.blob_hash) = blob_references.hash AND r.reason = 'csam' AND r.status = 'pending' AND r.created_at > $3))
       OR NOT EXISTS (SELECT 1 FROM reports r WHERE lower(r.blob_hash) = blob_references.hash AND r.reason = 'csam' AND r.status = 'pending'))
  AND NOT EXISTS (
    SELECT 1 FROM removed_blobs rb WHERE rb.hash = blob_references.hash AND rb.reason = 'csam'
  );

-- name: NoteTakenBackDeletion :exec
-- Called before an owner's delete is taken back; does nothing when there is none.
INSERT INTO taken_back_deletions (hash, pubkey, deleted_at, taken_back_at)
SELECT br.hash, br.pubkey, br.deleted_at, CAST($3 AS BIGINT)
FROM blob_references br
WHERE br.pubkey = $1 AND br.hash = $2 AND br.deleted_at IS NOT NULL;

-- name: ListOwnerDeletions :many
-- Every time an owner deleted the file while it was reported. taken_back_at is
-- 0 for a delete that still stands.
SELECT t.pubkey, t.deleted_at, t.taken_back_at
FROM taken_back_deletions t
WHERE t.hash = $1
UNION ALL
SELECT br.pubkey, CAST(COALESCE(br.deleted_at, 0) AS BIGINT), CAST(0 AS BIGINT)
FROM blob_references br
WHERE br.hash = $1 AND br.deleted_at IS NOT NULL
ORDER BY 2;

-- name: ForgetTakenBackDeletions :exec
-- Once no csam report about the file is left, the note has no purpose.
DELETE FROM taken_back_deletions
WHERE taken_back_deletions.hash = $1
  AND NOT EXISTS (
    SELECT 1 FROM reports r WHERE lower(r.blob_hash) = taken_back_deletions.hash AND r.reason = 'csam' AND r.status <> 'dismissed'
  );
