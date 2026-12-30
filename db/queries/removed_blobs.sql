-- name: AddRemovedBlob :exec
-- reason 'csam' means preserved, and it is final: no later removal for
-- another reason may turn evidence back into something deletable.
INSERT INTO removed_blobs (hash, reason, removed_by, report_id, created_at)
VALUES ($1, $2, $3, $4, $5)
ON CONFLICT (hash) DO UPDATE SET
    reason = excluded.reason,
    removed_by = excluded.removed_by,
    report_id = excluded.report_id,
    created_at = excluded.created_at
WHERE removed_blobs.reason <> 'csam';

-- name: IsHashRemoved :one
SELECT EXISTS(
    SELECT 1 FROM removed_blobs WHERE hash = $1
) as removed;

-- name: HideReportedBlob :exec
-- With hide_reported_csam on: hides a file while its report is open. Never
-- replaces a real removal.
INSERT INTO removed_blobs (hash, reason, removed_by, report_id, created_at)
VALUES ($1, 'csam-pending', 'report', $2, $3)
ON CONFLICT (hash) DO NOTHING;

-- name: ReleaseReportedBlob :exec
-- Ends that once no such report is open.
DELETE FROM removed_blobs
WHERE removed_blobs.hash = $1 AND removed_blobs.reason = 'csam-pending'
  AND NOT EXISTS (SELECT 1 FROM reports r WHERE lower(r.blob_hash) = removed_blobs.hash AND r.reason = 'csam' AND r.status = 'pending');

-- name: IsHashPreserved :one
SELECT EXISTS(
    SELECT 1 FROM removed_blobs WHERE hash = $1 AND reason = 'csam'
) as preserved;

-- name: GetRemovedBlob :one
SELECT *
FROM removed_blobs
WHERE hash = $1;

-- name: ListRemovedBlobs :many
SELECT *
FROM removed_blobs
ORDER BY created_at DESC
LIMIT $1 OFFSET $2;

-- name: GetRemovedBlobCount :one
SELECT COUNT(*) as count
FROM removed_blobs;

-- name: DeleteRemovedBlob :exec
DELETE FROM removed_blobs
WHERE hash = $1 AND reason <> 'csam';
