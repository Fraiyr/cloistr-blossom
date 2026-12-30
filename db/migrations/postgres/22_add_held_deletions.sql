-- +migrate Up
-- Waiting for a running save would make every read of these tables wait behind
-- it. Give up instead; the pod restarts and tries again.
SET LOCAL lock_timeout = '10s';
-- A delete of a file with an open csam report hides the file and is carried
-- out later (see HideBlobReference): deleted_at is when the owner deleted it.
ALTER TABLE blob_references ADD COLUMN deleted_at BIGINT;
-- When such a file is uploaded again after every owner had deleted it, people
-- see the new upload's date and type; created and type keep the first one's.
ALTER TABLE blobs ADD COLUMN shown_created BIGINT;
ALTER TABLE blobs ADD COLUMN shown_type TEXT;
-- Who uploaded the reported file, when, and what it was, taken when the report
-- enters the csam category, so it survives the file.
ALTER TABLE reports ADD COLUMN uploader_pubkey TEXT;
ALTER TABLE reports ADD COLUMN uploaded_at BIGINT;
ALTER TABLE reports ADD COLUMN blob_size BIGINT;
ALTER TABLE reports ADD COLUMN blob_type TEXT;

-- +migrate Down
ALTER TABLE reports DROP COLUMN blob_type;
ALTER TABLE reports DROP COLUMN blob_size;
ALTER TABLE reports DROP COLUMN uploaded_at;
ALTER TABLE reports DROP COLUMN uploader_pubkey;
ALTER TABLE blobs DROP COLUMN shown_type;
ALTER TABLE blobs DROP COLUMN shown_created;
ALTER TABLE blob_references DROP COLUMN deleted_at;
