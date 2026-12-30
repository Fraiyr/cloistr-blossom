-- +migrate Up
-- PUT /media stores a processed copy under a new hash and never the original.
-- This is the only record that the two belong together, so that a removal or a
-- hold can name every copy. Rows outlive the file on purpose; they hold
-- hashes, no key and no content.
CREATE TABLE IF NOT EXISTS media_derivations (
    original_hash  TEXT NOT NULL,
    processed_hash TEXT NOT NULL,
    created_at     INTEGER NOT NULL,
    PRIMARY KEY (original_hash, processed_hash)
);
CREATE INDEX IF NOT EXISTS idx_media_derivations_processed ON media_derivations(processed_hash);

-- An owner who deleted a reported file and then uploaded it again. Taking the
-- delete back clears it from blob_references; this keeps the fact for the
-- report. Dropped when the report is dismissed.
CREATE TABLE IF NOT EXISTS taken_back_deletions (
    hash          TEXT NOT NULL,
    pubkey        TEXT NOT NULL,
    deleted_at    INTEGER NOT NULL,
    taken_back_at INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_taken_back_deletions_hash ON taken_back_deletions(hash);

-- +migrate Down
DROP TABLE IF EXISTS taken_back_deletions;
DROP TABLE IF EXISTS media_derivations;
