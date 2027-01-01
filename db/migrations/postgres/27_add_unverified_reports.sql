-- +migrate Up
-- Give up rather than make reads wait behind a running change.
SET LOCAL lock_timeout = '10s';
-- Reports sent without a signature (the plain report form). reporter_addr is a
-- keyed fingerprint of the sender's address, never the address itself; it
-- exists only to allow one open report per file and address and a limit per
-- address.
ALTER TABLE reports ADD COLUMN unverified BOOLEAN NOT NULL DEFAULT FALSE;
ALTER TABLE reports ADD COLUMN reporter_addr TEXT;
CREATE UNIQUE INDEX IF NOT EXISTS reports_one_open_unverified
    ON reports (blob_hash, reporter_addr) WHERE unverified AND status = 'pending';
CREATE INDEX IF NOT EXISTS reports_unverified_created ON reports (created_at) WHERE unverified;
CREATE TABLE IF NOT EXISTS report_addr_key (id INTEGER PRIMARY KEY, key TEXT NOT NULL);

-- +migrate Down
DROP TABLE IF EXISTS report_addr_key;
DROP INDEX IF EXISTS reports_unverified_created;
DROP INDEX IF EXISTS reports_one_open_unverified;
ALTER TABLE reports DROP COLUMN reporter_addr;
ALTER TABLE reports DROP COLUMN unverified;
