-- +migrate Up
-- Give up rather than make reads wait behind a running change.
SET LOCAL lock_timeout = '10s';
-- When a person recorded that the storage hold for a preserved report is set.
ALTER TABLE reports ADD COLUMN hold_set_at BIGINT;
ALTER TABLE reports ADD COLUMN hold_set_by TEXT;

-- +migrate Down
ALTER TABLE reports DROP COLUMN hold_set_by;
ALTER TABLE reports DROP COLUMN hold_set_at;
