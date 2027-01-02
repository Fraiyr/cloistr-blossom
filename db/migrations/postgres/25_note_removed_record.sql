-- +migrate Up
-- Give up rather than make deletes wait behind a running change.
SET LOCAL lock_timeout = '10s';
-- What the record of a file held, kept with the removal of its bytes and gone
-- with it. A report that comes while the bytes are still there needs it: who
-- uploaded the file, and the key that opens it.
ALTER TABLE object_removals ADD COLUMN uploader_pubkey TEXT;
ALTER TABLE object_removals ADD COLUMN uploaded_at BIGINT;
ALTER TABLE object_removals ADD COLUMN blob_size BIGINT;
ALTER TABLE object_removals ADD COLUMN blob_type TEXT;
ALTER TABLE object_removals ADD COLUMN encryption_mode TEXT;
ALTER TABLE object_removals ADD COLUMN encrypted_dek TEXT;
ALTER TABLE object_removals ADD COLUMN encryption_nonce TEXT;
ALTER TABLE object_removals ADD COLUMN original_size BIGINT;
-- Everyone who owned it at that moment, as JSON.
ALTER TABLE object_removals ADD COLUMN owners TEXT;

-- +migrate Down
ALTER TABLE object_removals DROP COLUMN owners;
ALTER TABLE object_removals DROP COLUMN original_size;
ALTER TABLE object_removals DROP COLUMN encryption_nonce;
ALTER TABLE object_removals DROP COLUMN encrypted_dek;
ALTER TABLE object_removals DROP COLUMN encryption_mode;
ALTER TABLE object_removals DROP COLUMN blob_type;
ALTER TABLE object_removals DROP COLUMN blob_size;
ALTER TABLE object_removals DROP COLUMN uploaded_at;
ALTER TABLE object_removals DROP COLUMN uploader_pubkey;
