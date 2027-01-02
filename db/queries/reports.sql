-- name: CreateReport :one
INSERT INTO reports (reporter_pubkey, blob_hash, blob_url, reason, details, status, created_at)
VALUES ($1, $2, $3, $4, $5, 'pending', $6)
RETURNING *;

-- name: GetReport :one
SELECT *
FROM reports
WHERE id = $1
LIMIT 1;

-- name: ListPendingReports :many
-- csam first, then signed before unsigned: a flood of unsigned reports must
-- not bury the ones that matter.
SELECT *
FROM reports
WHERE status = 'pending'
ORDER BY (reason = 'csam') DESC, unverified ASC, created_at ASC
LIMIT $1 OFFSET $2;

-- name: ListAllReports :many
SELECT *
FROM reports
ORDER BY created_at DESC
LIMIT $1 OFFSET $2;

-- name: ListReportsByStatus :many
SELECT *
FROM reports
WHERE status = $1
ORDER BY created_at DESC
LIMIT $2 OFFSET $3;

-- name: ListReportsByBlobHash :many
SELECT *
FROM reports
WHERE blob_hash = $1
ORDER BY created_at DESC;

-- name: UpdateReportStatus :execrows
-- 'preserved' has no way out through the app. seen is the category the decision
-- was made for; empty for one that holds for every category.
UPDATE reports
SET status = $1, action_taken = $2, reviewed_by = $3, reviewed_at = $4
WHERE id = $5 AND status <> 'preserved' AND (reason = sqlc.arg(seen) OR CAST(sqlc.arg(seen) AS TEXT) = '');

-- name: MarkReportCSAM :execrows
UPDATE reports
SET reason = 'csam'
WHERE id = $1 AND status = 'pending';

-- name: HasCSAMReportSince :one
-- A csam report that was not dismissed and was made at or after $2: what an
-- overdue removal must never pass over.
SELECT EXISTS(
    SELECT 1 FROM reports r
    WHERE lower(r.blob_hash) = $1 AND r.reason = 'csam' AND r.status <> 'dismissed' AND r.created_at >= $2
) AS reported;

-- name: HasCSAMReport :one
-- True while any report that was not dismissed puts the file in this category,
-- so acting on a sibling report about the same file cannot delete it.
SELECT EXISTS(
    SELECT 1 FROM reports
    WHERE lower(blob_hash) = $1 AND reason = 'csam' AND status <> 'dismissed'
) as has_report;

-- name: GetPendingReportCount :one
SELECT COUNT(*) as count
FROM reports
WHERE status = 'pending';

-- name: GetReportCountByBlobHash :one
SELECT COUNT(*) as count
FROM reports
WHERE blob_hash = $1;

-- name: GetReportStats :one
SELECT
    COUNT(*) as total_reports,
    COUNT(*) FILTER (WHERE status IN ('actioned', 'preserved')) as reports_actioned,
    COUNT(*) FILTER (WHERE status = 'dismissed') as reports_dismissed,
    COUNT(*) FILTER (WHERE action_taken = 'removed') as blobs_removed,
    COUNT(*) FILTER (WHERE action_taken = 'user_banned') as users_banned
FROM reports;

-- name: HasPendingCSAMReport :one
-- While true, deletes of the file are held back.
SELECT EXISTS(
    SELECT 1 FROM reports r WHERE lower(r.blob_hash) = $1 AND r.reason = 'csam' AND r.status = 'pending'
) as pending;

-- name: SnapshotReportedBlob :exec
-- Copies who uploaded the file, when, its size and type into the report.
UPDATE reports
SET uploader_pubkey = (SELECT b.pubkey FROM blobs b WHERE b.hash = lower(reports.blob_hash)),
    uploaded_at = (SELECT b.created FROM blobs b WHERE b.hash = lower(reports.blob_hash)),
    blob_size = (SELECT b.size FROM blobs b WHERE b.hash = lower(reports.blob_hash)),
    blob_type = (SELECT b.type FROM blobs b WHERE b.hash = lower(reports.blob_hash))
WHERE reports.id = $1 AND reports.uploader_pubkey IS NULL;

-- name: AddReportNote :exec
UPDATE reports
SET details = CASE WHEN COALESCE(details, '') = '' THEN CAST(sqlc.arg(note) AS TEXT) ELSE details || ' ' || CAST(sqlc.arg(note) AS TEXT) END
WHERE id = sqlc.arg(id);

-- name: NoteReportedFile :exec
-- The same from what was known before the record was deleted.
UPDATE reports
SET uploader_pubkey = $2, uploaded_at = $3, blob_size = $4, blob_type = $5
WHERE id = $1 AND uploader_pubkey IS NULL;

-- name: ListCSAMAlerts :many
-- Reports somebody must know about: open ones, and those preserved since $1.
SELECT id, status, created_at, reviewed_at, hold_set_at,
       EXISTS(SELECT 1 FROM blobs b WHERE b.hash = lower(reports.blob_hash)) AS has_file,
       CAST(uploader_pubkey IS NOT NULL AS BOOLEAN) AS was_here
FROM reports
WHERE (reason = 'csam' AND status = 'pending')
   OR (status = 'preserved' AND reviewed_at > $1)
ORDER BY (status = 'preserved') DESC, unverified ASC, id
LIMIT 1000;

-- name: SetReportHold :execrows
-- The first record counts.
UPDATE reports
SET hold_set_at = $2, hold_set_by = $3
WHERE id = $1 AND status = 'preserved' AND hold_set_at IS NULL;

-- name: CreateLimitedReport :one
INSERT INTO reports (reporter_pubkey, blob_hash, blob_url, reason, details, status, created_at, unverified, reporter_addr)
VALUES ($1, $2, $3, $4, $5, 'pending', $6, $7, $8)
RETURNING *;

-- name: HasOpenReportFromAddr :one
SELECT EXISTS(
    SELECT 1 FROM reports
    WHERE blob_hash = $1 AND reporter_addr = $2 AND status = 'pending'
) AS open;

-- name: HasOpenCSAMReportFromAddr :one
SELECT EXISTS(
    SELECT 1 FROM reports
    WHERE blob_hash = $1 AND reporter_addr = $2 AND status = 'pending' AND reason = 'csam'
) AS open;

-- name: CountLimitedReportsSince :one
-- Reports of every kind but csam. Signed and unsigned ones are counted apart,
-- so that a flood of one does not close the other. Reports the server files
-- itself have no address.
SELECT COUNT(*) FROM reports
WHERE reporter_addr IS NOT NULL AND unverified = $1 AND created_at >= $2 AND reason <> 'csam';

-- name: CountReportsFromAddrSince :one
SELECT COUNT(*) FROM reports
WHERE reporter_addr = $1 AND created_at >= $2 AND reason <> 'csam';

-- name: CountLimitedCSAMReportsSince :one
-- csam reports, about files that are here or about files that are not: anybody
-- can make up a hash, so those must not use up the room for the others.
SELECT COUNT(*) FROM reports
WHERE reporter_addr IS NOT NULL AND unverified = $1 AND created_at >= $2 AND reason = 'csam'
  AND EXISTS(SELECT 1 FROM blobs b WHERE b.hash = reports.blob_hash) = CAST(sqlc.arg(file_here) AS BOOLEAN);

-- name: CountCSAMReportsFromAddrSince :one
SELECT COUNT(*) FROM reports
WHERE reporter_addr = $1 AND created_at >= $2 AND reason = 'csam'
  AND EXISTS(SELECT 1 FROM blobs b WHERE b.hash = reports.blob_hash) = CAST(sqlc.arg(file_here) AS BOOLEAN);

-- name: InsertReportAddrKey :exec
INSERT INTO report_addr_key(id, key) VALUES (1, $1)
ON CONFLICT (id) DO NOTHING;

-- name: GetReportAddrKey :one
SELECT key FROM report_addr_key WHERE id = 1;
