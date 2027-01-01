-- +migrate Up
-- Give up rather than make reads wait behind a running change.
SET LOCAL lock_timeout = '10s';
-- unverified: sent without a signature (the plain report form). reporter_addr,
-- kept for every report from outside, signed or not, is a keyed fingerprint of
-- the sender's address, never the address itself; it exists only to allow one
-- open report per file and address and a limit per address.
ALTER TABLE reports ADD COLUMN unverified BOOLEAN NOT NULL DEFAULT FALSE;
ALTER TABLE reports ADD COLUMN reporter_addr TEXT;
-- Not for csam: such a report is taken beside another open one, and moving a
-- report into that category must never fail here.
CREATE UNIQUE INDEX IF NOT EXISTS reports_one_open_per_addr
    ON reports (blob_hash, reporter_addr)
    WHERE reporter_addr IS NOT NULL AND status = 'pending' AND reason <> 'csam';
CREATE INDEX IF NOT EXISTS reports_from_addr_created ON reports (created_at) WHERE reporter_addr IS NOT NULL;
CREATE TABLE IF NOT EXISTS report_addr_key (id INTEGER PRIMARY KEY, key TEXT NOT NULL);

-- +migrate Down
DROP TABLE IF EXISTS report_addr_key;
DROP INDEX IF EXISTS reports_from_addr_created;
DROP INDEX IF EXISTS reports_one_open_per_addr;
ALTER TABLE reports DROP COLUMN reporter_addr;
ALTER TABLE reports DROP COLUMN unverified;
